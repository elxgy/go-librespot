//go:build test_unit

package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
