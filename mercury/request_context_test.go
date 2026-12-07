//go:build test_unit

package mercury

import (
	"context"
	"errors"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/ap"
)

func TestRequestDeadlineWhileEnqueueBlocked(t *testing.T) {
	accesspoint := ap.NewAccesspoint(&librespot.NullLogger{}, nil, "", context.Background())
	defer accesspoint.Close()
	client := NewClient(&librespot.NullLogger{}, accesspoint, context.Background())
	client.recvLoopOnce.Do(func() {})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := client.Request(ctx, "GET", "hm://test", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	client.reqsMu.Lock()
	defer client.reqsMu.Unlock()
	if len(client.reqs) != 0 {
		t.Fatal("cancelled request still pending")
	}
}
