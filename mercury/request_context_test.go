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
func (a *replacementAP) SendForGeneration(ctx context.Context, generation <-chan struct{}, _ ap.PacketType, _ []byte) error {
	close(a.sent)
	if a.sendImmediately {
		return nil
	}
	select {
	case <-generation:
		return ap.ErrAccesspointReconnected
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestRequestFailsOnConnectionReplacementAfterSend(t *testing.T) {
	a := &replacementAP{done: make(chan struct{}), generation: make(chan struct{}), packets: make(chan ap.Packet), sent: make(chan struct{})}
	c := &Client{ap: a, log: &librespot.NullLogger{}, baseCtx: context.Background(), reqs: make(map[uint64]hermesRequest), reqChan: make(chan hermesRequest)}
	result := make(chan error, 1)
	go func() { _, err := c.Request(context.Background(), "GET", "hm://test", nil, nil); result <- err }()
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

func TestRequestFailsOnReplacementWhileAwaitingResponse(t *testing.T) {
	a := &replacementAP{done: make(chan struct{}), generation: make(chan struct{}), packets: make(chan ap.Packet), sent: make(chan struct{}), sendImmediately: true}
	c := &Client{ap: a, log: &librespot.NullLogger{}, baseCtx: context.Background(), reqs: make(map[uint64]hermesRequest), reqChan: make(chan hermesRequest)}
	result := make(chan error, 1)
	go func() { _, err := c.Request(context.Background(), "GET", "hm://test", nil, nil); result <- err }()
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
