//go:build test_unit

package dealer

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"

	"github.com/coder/websocket"
	"net/http"

	librespot "github.com/elxgy/go-librespot"
	"sync"
	"testing"
	"testing/synctest"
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

func TestDeliveryAtDeadlineCannotBeClaimed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := NewDealer(&librespot.NullLogger{}, &http.Client{}, nil, nil, context.Background())
		requests := make(chan Request)
		d.requestReceivers["command"] = requestReceiver{c: requests}
		msg := &RawMessage{MessageIdent: "command"}
		msg.Payload.Compressed = []byte(`{}`)
		d.handleRequest(msg)
		var received bool
		var claimed bool
		go func() {
			time.Sleep(dealerReplyTimeout)
			select {
			case req := <-requests:
				received = true
				claimed = req.Claim()
			default:
			}
		}()
		time.Sleep(dealerReplyTimeout + time.Millisecond)
		synctest.Wait()
		if received && claimed {
			t.Fatal("expired request was claimed")
		}
		d.Close()
		d.requestWG.Wait()
	})
}

func TestOverloadSendsFailureReply(t *testing.T) {
	replies := make(chan Reply, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var reply Reply
		if json.Unmarshal(data, &reply) == nil {
			replies <- reply
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	d := NewDealer(&librespot.NullLogger{}, &http.Client{}, nil, nil, context.Background())
	d.conn = conn
	d.requestReceivers["command"] = requestReceiver{c: make(chan Request)}
	msg := &RawMessage{MessageIdent: "command", Key: "overload"}
	msg.Payload.Compressed = []byte(`{}`)
	for i := 0; i <= dealerMaxRequests; i++ {
		d.handleRequest(msg)
	}
	select {
	case reply := <-replies:
		if reply.Key != "overload" || reply.Payload.Success {
			t.Fatalf("unexpected reply: %+v", reply)
		}
	case <-ctx.Done():
		t.Fatal("no overload reply")
	}
	d.Close()
	d.requestWG.Wait()
}
