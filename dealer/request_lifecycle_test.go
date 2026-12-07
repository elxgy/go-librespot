//go:build test_unit

package dealer

import (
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
