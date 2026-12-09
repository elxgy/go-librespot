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

type replacementAP struct {
	done            chan struct{}
	generation      chan struct{}
	packets         chan ap.Packet
	sent            chan struct{}
	sendImmediately bool
}

func (a *replacementAP) Done() <-chan struct{}                     { return a.done }
func (a *replacementAP) GenerationDone() <-chan struct{}           { return a.generation }
func (a *replacementAP) Receive(...ap.PacketType) <-chan ap.Packet { return a.packets }
func (a *replacementAP) SendConnForGeneration(ctx context.Context, generation <-chan struct{}, _ ap.PacketType, _ []byte) (ap.ConnID, error) {
	close(a.sent)
	if a.sendImmediately {
		return 1, nil
	}
	select {
	case <-generation:
		return 0, ap.ErrAccesspointReconnected
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (a *replacementAP) DropConn(ap.ConnID) {}

func TestKeyRequestFailsOnConnectionReplacementAfterSend(t *testing.T) {
	a := &replacementAP{done: make(chan struct{}), generation: make(chan struct{}), packets: make(chan ap.Packet), sent: make(chan struct{})}
	p := &KeyProvider{ap: a, log: &librespot.NullLogger{}, baseCtx: context.Background(), reqs: make(map[uint32]keyRequest), reqChan: make(chan keyRequest)}
	result := make(chan error, 1)
	go func() { _, err := p.Request(context.Background(), []byte("track"), []byte("file")); result <- err }()
	select {
	case <-a.sent:
	case <-time.After(time.Second):
		t.Fatal("send did not start")
	}
	close(a.generation)
	select {
	case err := <-result:
		if !errors.Is(err, ap.ErrAccesspointReconnected) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("request did not fail")
	}
	close(a.done)
}

func TestKeyRequestFailsOnReplacementWhileAwaitingResponse(t *testing.T) {
	a := &replacementAP{done: make(chan struct{}), generation: make(chan struct{}), packets: make(chan ap.Packet), sent: make(chan struct{}), sendImmediately: true}
	p := &KeyProvider{ap: a, log: &librespot.NullLogger{}, baseCtx: context.Background(), reqs: make(map[uint32]keyRequest), reqChan: make(chan keyRequest)}
	result := make(chan error, 1)
	go func() { _, err := p.Request(context.Background(), []byte("track"), []byte("file")); result <- err }()
	select {
	case <-a.sent:
	case <-time.After(time.Second):
		t.Fatal("send did not start")
	}
	close(a.generation)
	select {
	case err := <-result:
		if !errors.Is(err, ap.ErrAccesspointReconnected) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("request did not fail")
	}
	close(a.done)
}
