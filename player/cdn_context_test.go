//go:build test_unit

package player

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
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
