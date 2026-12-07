//go:build test_unit

package audio

import (
	"context"
	"errors"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/ap"
)

func TestKeyRequestDeadlineWhileEnqueueBlocked(t *testing.T) {
	accesspoint := ap.NewAccesspoint(&librespot.NullLogger{}, nil, "", context.Background())
	defer accesspoint.Close()
	provider := NewAudioKeyProvider(&librespot.NullLogger{}, accesspoint, context.Background())
	provider.recvLoopOnce.Do(func() {})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := provider.Request(ctx, []byte("track"), []byte("file"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	provider.reqsMu.Lock()
	defer provider.reqsMu.Unlock()
	if len(provider.reqs) != 0 {
		t.Fatal("cancelled request still pending")
	}
}
