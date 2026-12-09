package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	librespot "github.com/elxgy/go-librespot"
)

const (
	DefaultChunkSize = 1024 * 1024
	PrefetchCount    = 3

	// chunkResponseHeaderTimeout bounds time-to-headers for a CDN request.
	chunkResponseHeaderTimeout = 10 * time.Second
)

// chunkReadTimeout bounds a full chunk download (headers + 1 MiB body,
// including retries) so a stalled CDN connection cannot hang the reader.
var chunkReadTimeout = 60 * time.Second

var contentRangeRegexp = regexp.MustCompile("^bytes (\\d+)-(\\d+)/(\\d+)$")

func parseContentRange(resp *http.Response) (start int64, end int64, size int64, err error) {
	header := resp.Header.Get("Content-Range")
	if len(header) == 0 {
		return 0, 0, 0, fmt.Errorf("invalid first chunk response status: no Content-Range header")
	}

	match := contentRangeRegexp.FindStringSubmatch(header)
	if len(match) == 0 {
		return 0, 0, 0, fmt.Errorf("invalid content range header: %s", header)
	} else if start, err = strconv.ParseInt(match[1], 10, 0); err != nil {
		return 0, 0, 0, fmt.Errorf("invalid content range start: %w", err)
	} else if end, err = strconv.ParseInt(match[2], 10, 0); err != nil {
		return 0, 0, 0, fmt.Errorf("invalid content range end: %w", err)
	} else if size, err = strconv.ParseInt(match[3], 10, 0); err != nil {
		return 0, 0, 0, fmt.Errorf("invalid content range size: %w", err)
	}

	return start, end, size, nil
}

type chunkItem struct {
	*sync.Cond

	data     []byte
	fetching bool
}

func newChunkItem() *chunkItem {
	return &chunkItem{Cond: sync.NewCond(&sync.Mutex{})}
}

type HttpChunkedReader struct {
	log    librespot.Logger
	client *http.Client

	// TODO: this url will expire at some point
	url *url.URL

	chunks []*chunkItem

	len int64
	pos int64

	prefetchMu sync.Mutex
	prefetchWg sync.WaitGroup
	ctx        context.Context
	cancel     context.CancelFunc

	loadMu   sync.Mutex
	loadCtx  context.Context
	stopLoad func() bool

	completeMu      sync.Mutex
	completedChunks int
	onComplete      func(io.ReaderAt, int64)
	onCompleteFired bool

	latMu     sync.Mutex
	latencies []time.Duration
}

func newChunkHTTPClient(caller *http.Client) *http.Client {
	if caller == nil {
		caller = http.DefaultClient
	}
	// Carry over the caller's transport settings but drop its Timeout: a
	// whole-body timeout (e.g. 30s) cannot fit a 1 MiB chunk on a slow link,
	// and no timeout at all would leave chunk fetches unbounded. The reader
	// bounds requests itself via chunkResponseHeaderTimeout and the per-chunk
	// context deadline.
	return &http.Client{
		Transport:     caller.Transport,
		CheckRedirect: caller.CheckRedirect,
		Jar:           caller.Jar,
	}
}

func NewHttpChunkedReader(log librespot.Logger, client *http.Client, audioUrl string) (_ *HttpChunkedReader, err error) {
	return NewHttpChunkedReaderContext(context.Background(), log, client, audioUrl)
}

func NewHttpChunkedReaderContext(constructionCtx context.Context, log librespot.Logger, client *http.Client, audioUrl string) (_ *HttpChunkedReader, err error) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &HttpChunkedReader{
		log:    log,
		client: newChunkHTTPClient(client),
		ctx:    ctx,
		cancel: cancel,
	}

	r.url, err = url.Parse(audioUrl)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed parsing resource url: %w", err)
	}

	defer func() {
		if err != nil {
			r.cancel()
		}
	}()

	// request the first chunk, needed for the complete content length
	firstChunkCtx, firstChunkCancel := context.WithTimeout(constructionCtx, chunkReadTimeout)
	defer firstChunkCancel()
	firstChunk, header, err := r.downloadChunk(firstChunkCtx, 0)
	if err != nil {
		return nil, fmt.Errorf("failed requesting first chunk: %w", err)
	}

	// parse the Content-Range header with the complete content length
	_, _, r.len, err = parseContentRange(&http.Response{Header: header})
	if err != nil {
		return nil, fmt.Errorf("invalid first chunk content range response: %w", err)
	}

	// create the necessary amount of chunks
	totalChunks := (r.len + DefaultChunkSize - 1) / DefaultChunkSize

	r.chunks = make([]*chunkItem, totalChunks)
	for i := int64(0); i < totalChunks; i++ {
		r.chunks[i] = newChunkItem()
	}

	r.chunks[0].data = firstChunk

	// The first chunk is fetched eagerly here, so count it towards completion.
	r.completedChunks = 1

	log.Debugf("fetched first chunk of %d, total size is %d bytes", len(r.chunks), r.len)
	return r, nil
}

// BindLoadContext keeps decoder setup and initial seek within the caller's deadline.
func (r *HttpChunkedReader) BindLoadContext(ctx context.Context) {
	r.loadMu.Lock()
	defer r.loadMu.Unlock()
	r.loadCtx = ctx
	r.stopLoad = context.AfterFunc(ctx, func() {
		r.loadMu.Lock()
		defer r.loadMu.Unlock()
		if r.loadCtx != nil {
			r.cancel()
		}
	})
}

// CompleteLoad transfers the reader to its independent stream lifetime.
func (r *HttpChunkedReader) CompleteLoad() error {
	r.loadMu.Lock()
	defer r.loadMu.Unlock()
	if r.loadCtx == nil {
		return nil
	}
	if err := r.loadCtx.Err(); err != nil {
		return err
	}
	r.stopLoad()
	r.loadCtx = nil
	r.stopLoad = nil
	return nil
}

func (r *HttpChunkedReader) closeErr(err error) error {
	if err != nil && r.isClosed() {
		r.loadMu.Lock()
		defer r.loadMu.Unlock()
		if r.loadCtx != nil && r.loadCtx.Err() != nil {
			return r.loadCtx.Err()
		}
		return net.ErrClosed
	}

	return err
}

func (r *HttpChunkedReader) isClosed() bool {
	return r.ctx.Err() != nil
}

// chunkStallTimeout is how long a chunk request may go without receiving a
// byte before it is abandoned and retried.
var chunkStallTimeout = 10 * time.Second

var errChunkStalled = errors.New("chunk download stalled")

func (r *HttpChunkedReader) downloadChunk(ctx context.Context, idx int) ([]byte, http.Header, error) {
	type chunkResponse struct {
		data   []byte
		header http.Header
	}

	// MaxElapsedTime is 0 so a stalled attempt (10s) still gets its retry
	// budget; the caller's ctx (bounded by chunkReadTimeout) caps total time.
	retryBackoff := backoff.WithContext(func() backoff.BackOff {
		b := backoff.NewExponentialBackOff()
		b.InitialInterval = 200 * time.Millisecond
		b.MaxInterval = 1 * time.Second
		b.MaxElapsedTime = 0
		return backoff.WithMaxRetries(b, 3)
	}(), ctx)

	res, err := backoff.RetryNotifyWithData(func() (chunkResponse, error) {
		data, header, err := r.downloadChunkOnce(ctx, idx)
		if err != nil {
			err = r.closeErr(err)
			if errors.Is(err, net.ErrClosed) {
				return chunkResponse{}, backoff.Permanent(err)
			}
			return chunkResponse{}, err
		}

		return chunkResponse{data, header}, nil
	}, retryBackoff, func(err error, _ time.Duration) {
		r.log.Debugf("retrying chunk %d: %v", idx, err)
	})
	return res.data, res.header, err
}

func (r *HttpChunkedReader) downloadChunkOnce(ctx context.Context, idx int) ([]byte, http.Header, error) {
	timeout := chunkStallTimeout
	attemptCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	stall := time.AfterFunc(timeout, func() { cancel(errChunkStalled) })
	defer stall.Stop()

	stalled := func(err error) error {
		if errors.Is(context.Cause(attemptCtx), errChunkStalled) {
			return errChunkStalled
		}
		return err
	}

	req, err := http.NewRequestWithContext(attemptCtx, "GET", r.url.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", librespot.UserAgent())
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d",
		idx*DefaultChunkSize,
		min(max(r.len, DefaultChunkSize), int64((idx+1)*DefaultChunkSize))-1,
	))

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, nil, stalled(err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusPartialContent {
		statusErr := &librespot.HTTPStatusError{Endpoint: "audio file", StatusCode: resp.StatusCode}
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return nil, nil, backoff.Permanent(statusErr)
		}
		return nil, nil, statusErr
	}

	data, err := io.ReadAll(r.measureLatency(&stallReader{resp.Body, stall, timeout}))
	if err != nil {
		return nil, nil, fmt.Errorf("failed reading chunk %d: %w", idx, stalled(err))
	}

	return data, resp.Header, nil
}

// stallReader restarts the stall timer whenever the body makes progress.
type stallReader struct {
	io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (r *stallReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.timer.Reset(r.timeout)
	}
	return n, err
}

func (r *HttpChunkedReader) downloadAndRead(idx int) ([]byte, error) {
	// One deadline covers the whole download+read of this chunk, including
	// all retry attempts; they share the same context instead of each
	// getting their own unbounded window.
	ctx, cancel := context.WithTimeout(r.ctx, chunkReadTimeout)
	defer cancel()

	data, _, err := r.downloadChunk(ctx, idx)
	if err != nil {
		return nil, fmt.Errorf("failed downloading chunk %d: %w", idx, r.closeErr(err))
	}

	return data, nil
}

func (r *HttpChunkedReader) fetchChunk(idx int) ([]byte, error) {
	chunk := r.chunks[idx]

	chunk.L.Lock()
	for {
		if r.isClosed() {
			chunk.L.Unlock()
			return nil, net.ErrClosed
		}

		if chunk.data != nil {
			data := chunk.data
			chunk.L.Unlock()
			return data, nil
		}

		if !chunk.fetching {
			chunk.fetching = true
			chunk.L.Unlock()
			break
		}

		chunk.Wait()
	}

	return r.downloadClaimedChunk(idx, chunk)
}

func (r *HttpChunkedReader) downloadClaimedChunk(idx int, chunk *chunkItem) ([]byte, error) {
	var data []byte
	var err error
	if r.isClosed() {
		err = net.ErrClosed
	} else {
		data, err = r.downloadAndRead(idx)
	}

	chunk.L.Lock()
	chunk.fetching = false
	if err != nil {
		chunk.Broadcast()
		chunk.L.Unlock()
		return nil, err
	}

	chunk.data = data
	chunk.Broadcast()
	chunk.L.Unlock()

	r.markChunkComplete()

	r.log.Debugf("fetched chunk %d/%d, size: %d", idx, len(r.chunks)-1, len(data))
	if r.isClosed() {
		return nil, net.ErrClosed
	}

	return data, nil
}

func (r *HttpChunkedReader) prefetchChunks(curr int) {
	for i := curr + 1; i < curr+1+PrefetchCount; i++ {
		if i >= len(r.chunks) {
			break
		}

		if !r.startPrefetch(i) {
			return
		}
	}
}

func (r *HttpChunkedReader) startPrefetch(idx int) bool {
	chunk := r.chunks[idx]

	r.prefetchMu.Lock()
	if r.isClosed() {
		r.prefetchMu.Unlock()
		return false
	}

	chunk.L.Lock()
	if chunk.data != nil || chunk.fetching {
		chunk.L.Unlock()
		r.prefetchMu.Unlock()
		return true
	}
	chunk.fetching = true
	chunk.L.Unlock()

	r.prefetchWg.Add(1)
	r.prefetchMu.Unlock()

	go func() {
		defer r.prefetchWg.Done()
		_, _ = r.downloadClaimedChunk(idx, chunk)
	}()

	return true
}

func (r *HttpChunkedReader) Read(p []byte) (n int, err error) {
	n, err = r.ReadAt(p, r.pos)
	r.pos += int64(n)
	return n, err
}

func (r *HttpChunkedReader) ReadAt(p []byte, pos int64) (n int, _ error) {
	if r.isClosed() {
		return 0, r.closeErr(net.ErrClosed)
	}

	chunkIdx, off := int(pos/DefaultChunkSize), int(pos%DefaultChunkSize)
	if chunkIdx >= len(r.chunks) {
		return 0, io.EOF
	}

	// start prefetching next chunks
	r.prefetchChunks(chunkIdx)

	n = 0
	for len(p) > 0 {
		if chunkIdx >= len(r.chunks) {
			return n, io.EOF
		}

		// get the chunk data
		chunk, err := r.fetchChunk(chunkIdx)
		if err != nil {
			return n, fmt.Errorf("failed reading chunk %d: %w", chunkIdx, err)
		}

		// read the chunk data
		c := chunk[min(off, len(chunk)):]
		if len(c) > len(p) {
			// the chunk is bigger than our output buffer, just copy everything and return
			n += copy(p, c[:len(p)])
			return n, nil
		}

		// the chunk is smaller than the available output buffer space, copy the chunk and advance
		n += copy(p, c)
		p = p[len(c):]

		// try to advance to next chunk
		chunkIdx++
		off = 0
	}

	return n, nil
}

func (r *HttpChunkedReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		if r.pos+offset < 0 || r.pos+offset >= r.len {
			return 0, fmt.Errorf("invalid seek position")
		}

		r.pos += offset
		return r.pos, nil
	case io.SeekStart:
		if offset < 0 || offset >= r.len {
			return 0, fmt.Errorf("invalid seek position")
		}

		r.pos = offset
		return r.pos, nil
	case io.SeekEnd:
		if r.len+offset < 0 || r.len+offset >= r.len {
			return 0, fmt.Errorf("invalid seek position")
		}

		r.pos = r.len + offset
		return r.pos, nil
	default:
		panic("unknown seek whence")
	}
}

func (r *HttpChunkedReader) measureLatency(rr io.Reader) io.Reader {
	return &LatencyReader{
		Reader:   rr,
		Callback: r.recordLatency,
	}
}

func (r *HttpChunkedReader) recordLatency(latency time.Duration) {
	r.latMu.Lock()
	defer r.latMu.Unlock()

	r.latencies = append(r.latencies, latency)
}

func (r *HttpChunkedReader) latencySnapshot() []time.Duration {
	r.latMu.Lock()
	defer r.latMu.Unlock()

	latencies := make([]time.Duration, len(r.latencies))
	copy(latencies, r.latencies)
	return latencies
}

func (r *HttpChunkedReader) Size() int64 {
	return r.len
}

// OnComplete registers a callback invoked once, in a separate goroutine, as
// soon as every chunk has been downloaded. The callback receives the reader as
// an io.ReaderAt (serving the fully-buffered chunks) and the total size, which
// allows the complete encrypted file to be persisted to a cache. If the file is
// already fully downloaded, the callback fires immediately.
func (r *HttpChunkedReader) OnComplete(cb func(io.ReaderAt, int64)) {
	r.completeMu.Lock()
	r.onComplete = cb
	r.maybeFireComplete()
	r.completeMu.Unlock()
}

func (r *HttpChunkedReader) markChunkComplete() {
	r.completeMu.Lock()
	r.completedChunks++
	r.maybeFireComplete()
	r.completeMu.Unlock()
}

func (r *HttpChunkedReader) maybeFireComplete() {
	if r.onCompleteFired || r.onComplete == nil || r.completedChunks < len(r.chunks) {
		return
	}

	r.onCompleteFired = true
	cb := r.onComplete
	go cb(r, r.len)
}

func (r *HttpChunkedReader) Url() *url.URL {
	return r.url
}

func (r *HttpChunkedReader) InitialLatency() time.Duration {
	latencies := r.latencySnapshot()
	if len(latencies) == 0 {
		return 0
	}

	return latencies[0]
}

func (r *HttpChunkedReader) MaxLatency() time.Duration {
	latencies := r.latencySnapshot()
	if len(latencies) == 0 {
		return 0
	}

	maxLatency := latencies[0]
	for _, latency := range latencies {
		if latency > maxLatency {
			maxLatency = latency
		}
	}

	return maxLatency
}

func (r *HttpChunkedReader) MinLatency() time.Duration {
	latencies := r.latencySnapshot()
	if len(latencies) == 0 {
		return 0
	}

	minLatency := latencies[0]
	for _, latency := range latencies {
		if latency < minLatency {
			minLatency = latency
		}
	}

	return minLatency
}

func (r *HttpChunkedReader) AvgLatencyMs() float64 {
	latencies := r.latencySnapshot()
	if len(latencies) == 0 {
		return 0
	}

	var sum time.Duration
	for _, latency := range latencies {
		sum += latency
	}

	return float64(sum.Milliseconds()) / float64(len(latencies))
}

func (r *HttpChunkedReader) MedianLatency() time.Duration {
	latencies := r.latencySnapshot()
	if len(latencies) == 0 {
		return 0
	}

	slices.Sort(latencies)

	mid := len(latencies) / 2
	if len(latencies)%2 == 0 {
		return (latencies[mid-1] + latencies[mid]) / 2
	}

	return latencies[mid]
}

func (r *HttpChunkedReader) TotalTime() time.Duration {
	latencies := r.latencySnapshot()

	var sum time.Duration
	for _, latency := range latencies {
		sum += latency
	}
	return sum
}

func (r *HttpChunkedReader) Cancel() { r.cancel() }

func (r *HttpChunkedReader) Close() error {
	r.loadMu.Lock()
	if r.stopLoad != nil {
		r.stopLoad()
		r.stopLoad = nil
		r.loadCtx = nil
	}
	r.loadMu.Unlock()
	r.prefetchMu.Lock()
	r.cancel()
	r.prefetchMu.Unlock()

	for _, chunk := range r.chunks {
		chunk.L.Lock()
		chunk.Broadcast()
		chunk.L.Unlock()
	}

	r.prefetchWg.Wait()
	return nil
}
