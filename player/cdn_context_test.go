//go:build test_unit

package player

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
