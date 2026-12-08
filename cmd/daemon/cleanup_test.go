//go:build test_unit

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/ap"
	"github.com/elxgy/go-librespot/audio"
	"github.com/elxgy/go-librespot/output"
	"github.com/elxgy/go-librespot/player"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	metadatapb "github.com/elxgy/go-librespot/proto/spotify/metadata"
	"github.com/elxgy/go-librespot/vorbis"
	"google.golang.org/protobuf/proto"
)

type noopApiServer struct{}

func (noopApiServer) Emit(*ApiEvent)             {}
func (noopApiServer) Receive() <-chan ApiRequest { return nil }

type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) record(ev string) {
	l.mu.Lock()
	l.events = append(l.events, ev)
	l.mu.Unlock()
}

func (l *eventLog) indexOf(ev string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, got := range l.events {
		if got == ev {
			return i
		}
	}
	return -1
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

type instrumentedOutput struct {
	log        *eventLog
	reader     librespot.Float32Reader
	errCh      chan error
	stopCh     chan struct{}
	doneCh     chan struct{}
	decodedCh  chan struct{}
	paused     atomic.Bool
	closed     atomic.Bool
	closeOnce  sync.Once
	decodeOnce sync.Once
	failResume atomic.Pointer[error]
}

func newInstrumentedOutput(log *eventLog, reader librespot.Float32Reader) *instrumentedOutput {
	o := &instrumentedOutput{
		log:       log,
		reader:    reader,
		errCh:     make(chan error, 1),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
		decodedCh: make(chan struct{}),
	}
	o.paused.Store(true)
	go o.readLoop()
	return o
}

func (o *instrumentedOutput) readLoop() {
	defer func() {
		o.log.record("output:reader_stopped")
		close(o.doneCh)
	}()
	buf := make([]float32, 256)
	for {
		select {
		case <-o.stopCh:
			return
		default:
		}
		if o.paused.Load() {
			time.Sleep(time.Millisecond)
			continue
		}
		n, err := o.reader.Read(buf)
		if n > 0 {
			o.decodeOnce.Do(func() { close(o.decodedCh) })
			// Pace reads like a real audio sink so the 250ms fixture stays mid-track.
			select {
			case <-o.stopCh:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				select {
				case <-o.stopCh:
					return
				case <-time.After(2 * time.Millisecond):
				}
				continue
			}
			select {
			case <-o.stopCh:
				return
			default:
			}
			o.closed.Store(true)
			o.errCh <- err
			return
		}
	}
}

func (o *instrumentedOutput) Pause() error {
	o.paused.Store(true)
	return nil
}

func (o *instrumentedOutput) Resume() error {
	if ep := o.failResume.Load(); ep != nil {
		return *ep
	}
	o.paused.Store(false)
	return nil
}

func (o *instrumentedOutput) Drop() error {
	o.log.record("output:drop")
	return nil
}

func (o *instrumentedOutput) DelayMs() (int64, error) { return 0, nil }
func (o *instrumentedOutput) SetVolume(float32)       {}
func (o *instrumentedOutput) Error() <-chan error     { return o.errCh }
func (o *instrumentedOutput) Closed() bool            { return o.closed.Load() }

func (o *instrumentedOutput) Close() error {
	o.closeOnce.Do(func() {
		o.closed.Store(true)
		close(o.stopCh)
	})
	<-o.doneCh
	o.log.record("output:close")
	return nil
}

type trackedCloser struct {
	name   string
	log    *eventLog
	inner  io.Closer
	count  atomic.Int32
	closed chan struct{}
	once   sync.Once
}

func newTrackedCloser(name string, log *eventLog, inner io.Closer) *trackedCloser {
	return &trackedCloser{name: name, log: log, inner: inner, closed: make(chan struct{})}
}

func (c *trackedCloser) Close() error {
	c.count.Add(1)
	c.log.record(c.name)
	var err error
	if c.inner != nil {
		err = c.inner.Close()
	}
	c.once.Do(func() { close(c.closed) })
	return err
}

type trackedReaderAtCloser struct {
	*trackedCloser
	io.ReaderAt
}

type trackedAudioSource struct {
	librespot.AudioSource
	name   string
	log    *eventLog
	count  atomic.Int32
	closed chan struct{}
	once   sync.Once
}

func (s *trackedAudioSource) Close() error {
	s.count.Add(1)
	s.log.record(s.name)
	err := s.AudioSource.Close()
	s.once.Do(func() { close(s.closed) })
	return err
}

type nestedStreamBundle struct {
	stream        *player.Stream
	decoder       *trackedAudioSource
	decryptor     *trackedCloser
	chunkedReader *trackedCloser
	ownedCloser   *trackedCloser
}

func (b *nestedStreamBundle) waitClosed(t *testing.T) {
	t.Helper()
	for _, ch := range []chan struct{}{b.decoder.closed, b.decryptor.closed, b.chunkedReader.closed, b.ownedCloser.closed} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for nested stream closers (%s)", b.decoder.name)
		}
	}
}

func (b *nestedStreamBundle) assertClosedOnce(t *testing.T) {
	t.Helper()
	for name, cnt := range map[string]int32{
		b.decoder.name:       b.decoder.count.Load(),
		b.decryptor.name:     b.decryptor.count.Load(),
		b.chunkedReader.name: b.chunkedReader.count.Load(),
		b.ownedCloser.name:   b.ownedCloser.count.Load(),
	} {
		if cnt != 1 {
			t.Fatalf("%s closed %d times, want 1", name, cnt)
		}
	}
}

func (b *nestedStreamBundle) assertNotClosed(t *testing.T) {
	t.Helper()
	for name, cnt := range map[string]int32{
		b.decoder.name:       b.decoder.count.Load(),
		b.decryptor.name:     b.decryptor.count.Load(),
		b.chunkedReader.name: b.chunkedReader.count.Load(),
		b.ownedCloser.name:   b.ownedCloser.count.Load(),
	} {
		if cnt != 0 {
			t.Fatalf("%s closed %d times while still active", name, cnt)
		}
	}
}

func loadEncryptedSineOgg(t *testing.T, key []byte) []byte {
	t.Helper()
	plain, err := os.ReadFile(filepath.Join("..", "..", "vorbis", "testdata", "sine.ogg"))
	if err != nil {
		t.Fatal(err)
	}
	// AES-CTR is symmetric, so running Decryptor over plaintext produces matching ciphertext.
	encReader, err := audio.NewAesAudioDecryptor(bytes.NewReader(plain), key)
	if err != nil {
		t.Fatal(err)
	}
	cipherBytes := make([]byte, len(plain))
	if _, err := encReader.ReadAt(cipherBytes, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	return cipherBytes
}

func newNestedStream(t *testing.T, idByte byte, label string, log *eventLog) *nestedStreamBundle {
	t.Helper()
	key := bytes.Repeat([]byte{idByte}, 16)
	cipherBytes := loadEncryptedSineOgg(t, key)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int
		if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if end >= len(cipherBytes) {
			end = len(cipherBytes) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(cipherBytes)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(cipherBytes[start : end+1])
	}))
	t.Cleanup(server.Close)

	chunked, err := audio.NewHttpChunkedReaderContext(context.Background(), &librespot.NullLogger{}, server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	trackedChunked := newTrackedCloser(label+":chunked_reader_close", log, chunked)
	dec, err := audio.NewAesAudioDecryptor(&trackedReaderAtCloser{trackedCloser: trackedChunked, ReaderAt: chunked}, key)
	if err != nil {
		_ = chunked.Close()
		t.Fatal(err)
	}
	trackedDec := newTrackedCloser(label+":decryptor_close", log, dec)

	section := io.NewSectionReader(dec, 0, chunked.Size())
	vorbisDec, err := vorbis.New(&librespot.NullLogger{}, section, &vorbis.MetadataPage{}, 1)
	if err != nil {
		_ = dec.Close()
		t.Fatal(err)
	}
	trackedDecoder := &trackedAudioSource{
		AudioSource: vorbisDec,
		name:        label + ":decoder_close",
		log:         log,
		closed:      make(chan struct{}),
	}
	owned := newTrackedCloser(label+":owned_closer_close", log, nil)

	gid := bytes.Repeat([]byte{idByte}, 16)
	spotID := librespot.SpotifyIdFromGid(librespot.SpotifyIdTypeTrack, gid)
	media := librespot.NewMediaFromTrack(&metadatapb.Track{
		Gid:        gid,
		Name:       proto.String("track-" + label),
		Duration:   proto.Int32(250),
		Number:     proto.Int32(1),
		DiscNumber: proto.Int32(1),
		Album: &metadatapb.Album{
			Name: proto.String("album-" + label),
			Date: &metadatapb.Date{Year: proto.Int32(2026)},
		},
	})
	stream := player.WrapStream(bytes.Repeat([]byte{idByte}, 16), spotID, trackedDecoder, media, nil, trackedDec, owned)
	return &nestedStreamBundle{
		stream:        stream,
		decoder:       trackedDecoder,
		decryptor:     trackedDec,
		chunkedReader: trackedChunked,
		ownedCloser:   owned,
	}
}

func newTestAppPlayer(t *testing.T, log *eventLog) (*AppPlayer, *atomic.Pointer[instrumentedOutput]) {
	t.Helper()
	var currentOut atomic.Pointer[instrumentedOutput]
	p, err := player.NewPlayer(&player.Options{
		Log: &librespot.NullLogger{},
		NewOutput: func(reader librespot.Float32Reader, _ float32) (output.Output, error) {
			out := newInstrumentedOutput(log, reader)
			currentOut.Store(out)
			return out, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	timer := time.NewTimer(math.MaxInt64)
	timer.Stop()
	apPlayer := &AppPlayer{
		app: &App{
			log:    &librespot.NullLogger{},
			cfg:    &Config{Bitrate: 160},
			server: noopApiServer{},
		},
		player:        p,
		prodInfo:      &ap.ProductInfo{},
		prefetchTimer: timer,
		state: &State{
			device: &connectpb.DeviceInfo{},
			player: &connectpb.PlayerState{
				PlayOrigin:   &connectpb.PlayOrigin{},
				Suppressions: &connectpb.Suppressions{},
				Options:      &connectpb.ContextPlayerOptions{},
			},
		},
	}
	return apPlayer, &currentOut
}

func assertOrder(t *testing.T, log *eventLog, before string, after ...string) {
	t.Helper()
	bIdx := log.indexOf(before)
	if bIdx == -1 {
		t.Fatalf("missing event %q in %v", before, log.snapshot())
	}
	for _, ev := range after {
		aIdx := log.indexOf(ev)
		if aIdx == -1 {
			t.Fatalf("missing event %q in %v", ev, log.snapshot())
		}
		if bIdx >= aIdx {
			t.Fatalf("expected %q (idx %d) before %q (idx %d); log=%v", before, bIdx, ev, aIdx, log.snapshot())
		}
	}
}

func TestDaemonCloseDetachesOutputBeforeClosingNestedStreams(t *testing.T) {
	log := &eventLog{}
	apPlayer, outPtr := newTestAppPlayer(t, log)

	streamA := newNestedStream(t, 0x01, "A", log)
	streamB := newNestedStream(t, 0x02, "B", log)
	apPlayer.primaryStream = streamA.stream
	apPlayer.secondaryStream = streamB.stream

	if err := apPlayer.player.SetPrimaryStream(streamA.stream.Source, false, false); err != nil {
		t.Fatal(err)
	}
	apPlayer.player.SetSecondaryStream(streamB.stream.Source)

	select {
	case <-outPtr.Load().decodedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("instrumented output did not decode samples from stream A")
	}

	apPlayer.Close()

	streamA.waitClosed(t)
	streamB.waitClosed(t)
	streamA.assertClosedOnce(t)
	streamB.assertClosedOnce(t)

	if apPlayer.primaryStream != nil || apPlayer.secondaryStream != nil {
		t.Fatal("AppPlayer streams were not cleared on Close")
	}
	assertOrder(t, log, "output:reader_stopped", "output:close")
	assertOrder(t, log, "output:close",
		"A:decoder_close", "A:decryptor_close", "A:chunked_reader_close", "A:owned_closer_close",
		"B:decoder_close", "B:decryptor_close", "B:chunked_reader_close", "B:owned_closer_close",
	)
}

func TestDaemonStopPlaybackDetachesOutputBeforeClosingNestedStreams(t *testing.T) {
	log := &eventLog{}
	apPlayer, outPtr := newTestAppPlayer(t, log)

	streamA := newNestedStream(t, 0x03, "A", log)
	streamB := newNestedStream(t, 0x04, "B", log)
	apPlayer.primaryStream = streamA.stream
	apPlayer.secondaryStream = streamB.stream

	if err := apPlayer.player.SetPrimaryStream(streamA.stream.Source, false, false); err != nil {
		t.Fatal(err)
	}
	apPlayer.player.SetSecondaryStream(streamB.stream.Source)

	select {
	case <-outPtr.Load().decodedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("instrumented output did not decode samples")
	}

	if err := apPlayer.stopPlayback(context.Background()); err != nil {
		t.Fatal(err)
	}

	streamA.waitClosed(t)
	streamB.waitClosed(t)
	streamA.assertClosedOnce(t)
	streamB.assertClosedOnce(t)

	assertOrder(t, log, "output:reader_stopped", "output:close")
	assertOrder(t, log, "output:close",
		"A:decoder_close", "A:decryptor_close", "A:chunked_reader_close", "A:owned_closer_close",
		"B:decryptor_close", "B:chunked_reader_close", "B:owned_closer_close",
	)

	// Subsequent AppPlayer.Close must remain idempotent and never double-close resources.
	apPlayer.Close()
	streamA.assertClosedOnce(t)
	streamB.assertClosedOnce(t)
}

func TestDaemonSwitchDetachesOutputBeforeClosingOldNestedStream(t *testing.T) {
	log := &eventLog{}
	apPlayer, outPtr := newTestAppPlayer(t, log)

	streamA := newNestedStream(t, 0x05, "A", log)
	streamB := newNestedStream(t, 0x06, "B", log)
	apPlayer.primaryStream = streamA.stream
	apPlayer.secondaryStream = streamB.stream

	if err := apPlayer.player.SetPrimaryStream(streamA.stream.Source, false, false); err != nil {
		t.Fatal(err)
	}
	apPlayer.player.SetSecondaryStream(streamB.stream.Source)

	select {
	case <-outPtr.Load().decodedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("instrumented output did not decode samples from stream A")
	}

	apPlayer.state.player.Track = &connectpb.ProvidedTrack{Uri: streamB.stream.RequestedId.Uri()}
	if err := apPlayer.loadCurrentTrack(context.Background(), false, true); err != nil {
		t.Fatalf("loadCurrentTrack switch failed: %v", err)
	}

	streamA.waitClosed(t)
	streamA.assertClosedOnce(t)
	streamB.assertNotClosed(t)
	if apPlayer.primaryStream != streamB.stream || apPlayer.secondaryStream != nil {
		t.Fatal("switch did not promote stream B cleanly")
	}

	assertOrder(t, log, "output:drop",
		"A:decoder_close", "A:decryptor_close", "A:chunked_reader_close", "A:owned_closer_close",
	)

	apPlayer.Close()
	streamB.waitClosed(t)
	streamA.assertClosedOnce(t)
	streamB.assertClosedOnce(t)
	assertOrder(t, log, "output:close",
		"B:decoder_close", "B:decryptor_close", "B:chunked_reader_close", "B:owned_closer_close",
	)
}

func TestDaemonSwitchFailureStopsOutputBeforeClosingBothStreams(t *testing.T) {
	log := &eventLog{}
	apPlayer, outPtr := newTestAppPlayer(t, log)

	streamA := newNestedStream(t, 0x07, "A", log)
	streamB := newNestedStream(t, 0x08, "B", log)
	apPlayer.primaryStream = streamA.stream
	apPlayer.secondaryStream = streamB.stream

	if err := apPlayer.player.SetPrimaryStream(streamA.stream.Source, false, false); err != nil {
		t.Fatal(err)
	}
	apPlayer.player.SetSecondaryStream(streamB.stream.Source)

	select {
	case <-outPtr.Load().decodedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("instrumented output did not decode samples")
	}

	resumeErr := errors.New("audio device unavailable")
	outPtr.Load().failResume.Store(&resumeErr)

	apPlayer.state.player.Track = &connectpb.ProvidedTrack{Uri: streamB.stream.RequestedId.Uri()}
	if err := apPlayer.loadCurrentTrack(context.Background(), false, true); !errors.Is(err, resumeErr) {
		t.Fatalf("got %v, want %v", err, resumeErr)
	}

	streamA.waitClosed(t)
	streamB.waitClosed(t)
	streamA.assertClosedOnce(t)
	streamB.assertClosedOnce(t)

	assertOrder(t, log, "output:reader_stopped", "output:close")
	assertOrder(t, log, "output:close",
		"A:decryptor_close", "A:chunked_reader_close", "A:owned_closer_close",
		"B:decoder_close", "B:decryptor_close", "B:chunked_reader_close", "B:owned_closer_close",
	)

	apPlayer.Close()
	streamA.assertClosedOnce(t)
	streamB.assertClosedOnce(t)
}

func TestConcurrentCloseReleasesStreamsOnce(t *testing.T) {
	log := &eventLog{}
	appPlayer, out := newTestAppPlayer(t, log)
	stream := newNestedStream(t, 0x07, "concurrent", log)
	appPlayer.primaryStream = stream.stream
	if err := appPlayer.player.SetPrimaryStream(stream.stream.Source, false, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-out.Load().decodedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("output did not start")
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() { defer wg.Done(); appPlayer.Close() }()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent close did not finish")
	}
	stream.waitClosed(t)
	stream.assertClosedOnce(t)
}
