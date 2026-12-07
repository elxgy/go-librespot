//go:build test_unit

package dealer

import (
	"context"
	"net/http"

	librespot "github.com/elxgy/go-librespot"
	"sync"
	"testing"
	"time"
)

func TestRequestClaimAndReply(t *testing.T) {
	state := &requestState{deadline: time.Now().Add(time.Second), resp: make(chan bool, 1)}
	req := Request{state: state}
	if !req.Claim() || req.Claim() {
		t.Fatal("claim must succeed once")
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { req.Reply(true) })
	}
	wg.Wait()
	if !<-state.resp {
		t.Fatal("expected success")
	}
	select {
	case <-state.resp:
		t.Fatal("duplicate reply")
	default:
	}
}

func TestRequestClaimRejectsExpiredOrFinished(t *testing.T) {
	for _, state := range []*requestState{
		{deadline: time.Now().Add(-time.Second), resp: make(chan bool, 1)},
		{deadline: time.Now().Add(time.Second), finished: true, resp: make(chan bool, 1)},
	} {
		req := Request{state: state}
		if req.Claim() {
			t.Fatal("expired or finished request claimed")
		}
		req.Reply(true)
		select {
		case <-state.resp:
			t.Fatal("late reply accepted")
		default:
		}
	}
}

func TestBlockedReceiverBoundsOutstandingRequests(t *testing.T) {
	d := NewDealer(&librespot.NullLogger{}, &http.Client{}, nil, nil, context.Background())
	d.requestReceivers["command"] = requestReceiver{c: make(chan Request)}
	msg := &RawMessage{MessageIdent: "command"}
	msg.Payload.Compressed = []byte(`{}`)
	for i := 0; i < dealerMaxRequests+50; i++ {
		d.handleRequest(msg)
	}
	if got := len(d.requestSlots); got != dealerMaxRequests {
		t.Fatalf("got %d requests, want %d", got, dealerMaxRequests)
	}
	d.Close()
	d.requestWG.Wait()
	if got := len(d.requestSlots); got != 0 {
		t.Fatalf("%d requests left after close", got)
	}
}
