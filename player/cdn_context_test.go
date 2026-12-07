//go:build test_unit

package player

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/audio"
	"github.com/elxgy/go-librespot/output"
	downloadpb "github.com/elxgy/go-librespot/proto/spotify/download"
)

func TestCDNCandidatesShareCancellationWithoutQuarantine(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Range", "bytes 0-0/1")
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	p := &Player{cdnQuarantine: make(map[string]time.Time)}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := p.httpChunkedReaderFromStorageResolve(ctx, &librespot.NullLogger{}, server.Client(), &downloadpb.StorageResolveResponse{Result: downloadpb.StorageResolveResponse_CDN, Cdnurl: []string{server.URL, server.URL}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("request count = %d", calls.Load())
	}
	if len(p.cdnQuarantine) != 0 {
		t.Fatal("cancelled host quarantined")
	}
}

func TestCDNCandidatesShareOneConstructionDeadline(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer first.Close()
	secondStarted := make(chan struct{})
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(secondStarted)
		<-r.Context().Done()
	}))
	defer second.Close()
	p := &Player{cdnQuarantine: make(map[string]time.Time)}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := p.httpChunkedReaderFromStorageResolve(ctx, &librespot.NullLogger{}, second.Client(), &downloadpb.StorageResolveResponse{Result: downloadpb.StorageResolveResponse_CDN, Cdnurl: []string{first.URL, second.URL}})
		result <- err
	}()
	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("second candidate not attempted")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("second candidate did not stop")
	}
	secondURL, err := url.Parse(second.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.cdnQuarantine[secondURL.Host]; ok {
		t.Fatal("cancelled candidate quarantined")
	}
}

type chunkedReaderSource struct {
	reader *audio.HttpChunkedReader
	offset int64
}

func (s *chunkedReaderSource) Read(p []float32) (int, error) {
	buf := make([]byte, 64)
	if _, err := s.reader.ReadAt(buf, s.offset); err != nil {
		return 0, err
	}
	s.offset += audio.DefaultChunkSize
	return len(p), nil
}

func (s *chunkedReaderSource) Close() error              { return s.reader.Close() }
func (s *chunkedReaderSource) SetPositionMs(int64) error { return nil }
func (s *chunkedReaderSource) PositionMs() int64         { return 0 }

type pumpingOutput struct {
	reader librespot.Float32Reader
	errCh  chan error
	stop   chan struct{}
	done   chan struct{}
	once   sync.Once
	closed atomic.Bool
}

func newPumpingOutput(reader librespot.Float32Reader) *pumpingOutput {
	o := &pumpingOutput{
		reader: reader,
		errCh:  make(chan error, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(o.done)
		buf := make([]float32, 64)
		for {
			select {
			case <-o.stop:
				return
			default:
			}
			if _, err := o.reader.Read(buf); err != nil {
				o.closed.Store(true)
				o.errCh <- err
				return
			}
		}
	}()
	return o
}

func (o *pumpingOutput) Pause() error            { return nil }
func (o *pumpingOutput) Resume() error           { return nil }
func (o *pumpingOutput) Drop() error             { return nil }
func (o *pumpingOutput) DelayMs() (int64, error) { return 0, nil }
func (o *pumpingOutput) SetVolume(float32)       {}
func (o *pumpingOutput) Error() <-chan error     { return o.errCh }
func (o *pumpingOutput) Closed() bool            { return o.closed.Load() }
func (o *pumpingOutput) Close() error {
	o.once.Do(func() {
		o.closed.Store(true)
		close(o.stop)
	})
	<-o.done
	return nil
}

func TestLaterRangeRefusalSurfacesTypedSourceErrorForRecovery(t *testing.T) {
	for _, statusCode := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprintf("status_%d", statusCode), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == fmt.Sprintf("bytes=0-%d", audio.DefaultChunkSize-1) {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", audio.DefaultChunkSize-1, audio.DefaultChunkSize+1024))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(make([]byte, audio.DefaultChunkSize))
					return
				}
				w.WriteHeader(statusCode)
			}))
			defer server.Close()

			reader, err := audio.NewHttpChunkedReaderContext(context.Background(), &librespot.NullLogger{}, server.Client(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			src := &chunkedReaderSource{reader: reader}

			p := &Player{
				log:     &librespot.NullLogger{},
				cmd:     make(chan playerCmd),
				ev:      make(chan Event, 128),
				done:    make(chan struct{}),
				closing: make(chan struct{}),
				newOutput: func(r librespot.Float32Reader, _ float32) (output.Output, error) {
					return newPumpingOutput(r), nil
				},
			}
			go p.manageLoop()
			defer p.Close()

			if err := p.SetPrimaryStream(src, false, false); err != nil {
				t.Fatal(err)
			}

			deadline := time.After(3 * time.Second)
			for {
				select {
				case ev := <-p.Receive():
					if ev.Type != EventTypeStop {
						continue
					}
					if ev.Source != librespot.AudioSource(src) {
						t.Fatalf("event source = %v, want failing source", ev.Source)
					}
					var sourceErr *SourceError
					if !errors.As(ev.Err, &sourceErr) || sourceErr.Source != librespot.AudioSource(src) {
						t.Fatalf("expected SourceError for failing source, got %v", ev.Err)
					}
					var httpErr *librespot.HTTPStatusError
					if !errors.As(ev.Err, &httpErr) || httpErr.StatusCode != statusCode {
						t.Fatalf("expected HTTPStatusError %d, got %v", statusCode, ev.Err)
					}
					return
				case <-deadline:
					t.Fatal("timed out waiting for EventTypeStop")
				}
			}
		})
	}
}
