//go:build test_unit

package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
)

func TestChunkedReaderConstructionCancellation(t *testing.T) {
	for _, afterHeaders := range []bool{false, true} {
		t.Run(fmt.Sprintf("headers_sent_%v", afterHeaders), func(t *testing.T) {
			started := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if afterHeaders {
					w.Header().Set("Content-Range", "bytes 0-0/1")
					w.WriteHeader(http.StatusPartialContent)
					w.(http.Flusher).Flush()
				}
				close(started)
				<-r.Context().Done()
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)
			go func() {
				_, err := NewHttpChunkedReaderContext(ctx, &librespot.NullLogger{}, server.Client(), server.URL)
				result <- err
			}()
			<-started
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want cancellation", err)
				}
			case <-time.After(time.Second):
				t.Fatal("construction did not stop")
			}
		})
	}
}

func TestNetworkPrefetchCloseWaitsForRequests(t *testing.T) {
	started := make(chan struct{}, PrefetchCount)
	var handlers sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-1048575" {
			w.Header().Set("Content-Range", "bytes 0-1048575/4194304")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, DefaultChunkSize))
			return
		}
		handlers.Add(1)
		defer handlers.Done()
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	reader, err := NewHttpChunkedReaderContext(context.Background(), &librespot.NullLogger{}, server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ReadAt(make([]byte, 1), 0); err != nil {
		t.Fatal(err)
	}
	for range PrefetchCount {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("prefetch requests did not start")
		}
	}
	done := make(chan struct{})
	go func() { _ = reader.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("close did not wait for prefetch shutdown")
	}
	handlersDone := make(chan struct{})
	go func() { handlers.Wait(); close(handlersDone) }()
	select {
	case <-handlersDone:
	case <-time.After(3 * time.Second):
		t.Fatal("server requests survived close")
	}
	if _, err := reader.ReadAt(make([]byte, 1), 0); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("read after close: %v", err)
	}
}

func TestChunkedReaderSurvivesConstructionContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-0/1")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "x")
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	reader, err := NewHttpChunkedReaderContext(ctx, &librespot.NullLogger{}, server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	cancel()
	buf := make([]byte, 1)
	if _, err := reader.Read(buf); err != nil || string(buf) != "x" {
		t.Fatalf("read %q: %v", buf, err)
	}
}

func TestChunkedReaderReturnsTypedRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	_, err := NewHttpChunkedReaderContext(context.Background(), &librespot.NullLogger{}, server.Client(), server.URL)
	var status *librespot.HTTPStatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusForbidden {
		t.Fatalf("expected typed 403, got %v", err)
	}
}

func TestLaterRangeRefusalIsTyped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-1048575" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Range", "bytes 0-1048575/1048577")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, DefaultChunkSize))
	}))
	defer server.Close()
	reader, err := NewHttpChunkedReaderContext(context.Background(), &librespot.NullLogger{}, server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	_, err = reader.ReadAt(make([]byte, 1), DefaultChunkSize)
	var status *librespot.HTTPStatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusForbidden {
		t.Fatalf("expected typed later-range 403, got %v", err)
	}
}

func TestLoadContextControlsLaterRangeUntilHandoff(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-1048575" {
			w.Header().Set("Content-Range", "bytes 0-1048575/1048577")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, DefaultChunkSize))
			return
		}
		select {
		case <-started:
		default:
			close(started)
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	reader, err := NewHttpChunkedReaderContext(ctx, &librespot.NullLogger{}, server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	reader.BindLoadContext(ctx)
	result := make(chan error, 1)
	go func() { _, err := reader.ReadAt(make([]byte, 1), DefaultChunkSize); result <- err }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("later range did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("read did not stop")
	}
}

func TestCompletedLoadSurvivesContextCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-0/1")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "x")
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	reader, err := NewHttpChunkedReaderContext(ctx, &librespot.NullLogger{}, server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	reader.BindLoadContext(ctx)
	if err := reader.CompleteLoad(); err != nil {
		t.Fatal(err)
	}
	cancel()
	buf := make([]byte, 1)
	if _, err := reader.Read(buf); err != nil || string(buf) != "x" {
		t.Fatalf("read %q: %v", buf, err)
	}
}
