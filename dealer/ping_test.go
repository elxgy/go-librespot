//go:build test_unit

package dealer

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	librespot "github.com/elxgy/go-librespot"
)

// cuttableConn drops everything read and written once cut, like a connection
// whose network path went away without a FIN or an RST.
type cuttableConn struct {
	net.Conn
	cut *atomic.Bool
}

func (c *cuttableConn) Read(b []byte) (int, error) {
	for {
		n, err := c.Conn.Read(b)
		if err != nil || !c.cut.Load() {
			return n, err
		}
	}
}

func (c *cuttableConn) Write(b []byte) (int, error) {
	if c.cut.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// pipeListener hands the server ends of in-memory connections to an http.Server.
type pipeListener struct {
	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }

// fakeDealer is a dealer endpoint that answers every ping with a pong after
// pongDelay, reached over in-memory connections that the test can cut.
type fakeDealer struct {
	pongDelay time.Duration
	log       errorLog

	// requestAt, when set, pushes one player command on the first connection.
	requestAt time.Duration
	requested atomic.Bool
	replies   atomic.Int32

	// blockMessagesAt, when set, sends enough messages on the first connection
	// to fill the message receiver buffer and block recvLoop in handleMessage.
	blockMessagesAt time.Duration
	messagesSent    atomic.Bool

	listener  *pipeListener
	server    *http.Server
	transport *http.Transport
	served    chan struct{}
	handlers  sync.WaitGroup

	mu    sync.Mutex
	dials []time.Time
	cut   *atomic.Bool
}

func newFakeDealer(pongDelay time.Duration) *fakeDealer {
	f := &fakeDealer{
		pongDelay: pongDelay,
		listener:  &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})},
		served:    make(chan struct{}),
	}
	f.server = &http.Server{Handler: http.HandlerFunc(f.serveWebsocket)}
	f.transport = &http.Transport{
		// The returned conn counts as already past its TLS handshake.
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			client, server := net.Pipe()
			cut := &atomic.Bool{}

			f.mu.Lock()
			f.dials = append(f.dials, time.Now())
			f.cut = cut
			f.mu.Unlock()

			select {
			case f.listener.conns <- server:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &cuttableConn{Conn: client, cut: cut}, nil
		},
		TLSClientConfig: &tls.Config{},
	}
	go func() {
		defer close(f.served)
		_ = f.server.Serve(f.listener)
	}()
	return f
}

func (f *fakeDealer) serveWebsocket(w http.ResponseWriter, r *http.Request) {
	f.handlers.Add(1)
	defer f.handlers.Done()

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()

	if f.requestAt > 0 && f.requested.CompareAndSwap(false, true) {
		f.handlers.Add(1)
		go func() {
			defer f.handlers.Done()
			time.Sleep(f.requestAt)
			payload := base64.StdEncoding.EncodeToString([]byte(`{"command":{"endpoint":"transfer"}}`))
			msg := fmt.Sprintf(`{"type":"request","message_ident":%q,"key":"k1","payload":{"compressed":%q}}`, playerCommandUri, payload)
			_ = conn.Write(context.Background(), websocket.MessageText, []byte(msg))
		}()
	}

	if f.blockMessagesAt > 0 && f.messagesSent.CompareAndSwap(false, true) {
		f.handlers.Add(1)
		go func() {
			defer f.handlers.Done()
			time.Sleep(f.blockMessagesAt)
			msg := fmt.Sprintf(`{"type":"message","uri":%q,"payloads":["e30="]}`, testMessageUri)
			for range dealerMessageChanSize + 1 {
				if err := conn.Write(context.Background(), websocket.MessageText, []byte(msg)); err != nil {
					return
				}
			}
		}()
	}

	for {
		_, msg, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		if string(msg) != `{"type":"ping"}` {
			f.replies.Add(1)
			continue
		}
		// net.Pipe has no buffer: answer from another goroutine so this loop
		// keeps reading while the device is not, as a socket buffer would.
		f.handlers.Add(1)
		go func() {
			defer f.handlers.Done()
			time.Sleep(f.pongDelay)
			_ = conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"pong"}`))
		}()
	}
}

const (
	playerCommandUri = "hm://connect-state/v1/player/command"
	testMessageUri   = "hm://connect-state/v1/cluster"
)

func handleCommands(d *Dealer, handleFor time.Duration) {
	reqs := d.ReceiveRequest(playerCommandUri)
	go func() {
		for req := range reqs {
			time.Sleep(handleFor)
			req.Reply(true)
		}
	}()
}

// holdMessages blocks the message receiver for holdFor before draining all
// buffered messages, which holds recvLoop inside handleMessage once the
// channel buffer fills.
func holdMessages(d *Dealer, holdFor time.Duration) *atomic.Int32 {
	msgs := d.ReceiveMessage(testMessageUri)
	received := &atomic.Int32{}
	go func() {
		time.Sleep(holdFor)
		for range msgs {
			received.Add(1)
		}
	}()
	return received
}

type errorLog struct {
	librespot.NullLogger
	mu    sync.Mutex
	lines []string
}

func (l *errorLog) Errorf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *errorLog) count(prefix string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

const stuckWarning = "did not receive last pong from dealer"

func (f *fakeDealer) dealer() *Dealer {
	return NewDealer(
		&f.log,
		&http.Client{Transport: f.transport},
		func(context.Context) string { return "dealer.test:443" },
		func(context.Context, bool) (string, error) { return "token", nil },
		context.Background(),
	)
}

func (f *fakeDealer) cutCurrent() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cut.Store(true)
}

func (f *fakeDealer) dialTimes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.dials...)
}

func (f *fakeDealer) close() {
	_ = f.server.Close()
	<-f.served
	f.handlers.Wait()
	f.transport.CloseIdleConnections()
}

func runDealer(t *testing.T, f *fakeDealer) (stop func()) {
	stop, _ = runDealerWith(t, f)
	return stop
}

func runDealerWith(t *testing.T, f *fakeDealer) (stop func(), d *Dealer) {
	d = f.dealer()
	stop = func() {
		d.Close()
		f.close()
		synctest.Wait()
	}
	if err := d.Connect(context.Background()); err != nil {
		stop()
		t.Fatalf("connect: %v", err)
	}
	d.startReceiving()
	return stop, d
}

func TestDealerReplacesSilentConnectionWithin25s(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDealer(0)
		defer runDealer(t, f)()

		time.Sleep(2 * time.Minute)
		synctest.Wait()
		f.cutCurrent()
		cutAt := time.Now()

		time.Sleep(2 * time.Minute)
		synctest.Wait()

		dials := f.dialTimes()
		if len(dials) < 2 {
			t.Fatalf("the silent connection was never replaced (%d dial)", len(dials))
		}
		if took := dials[1].Sub(cutAt); took > 25*time.Second {
			t.Fatalf("the silent connection was replaced %s after the cut, want at most 25s", took)
		}
	})
}

func TestDealerKeepsSlowConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDealer(5 * time.Second)
		defer runDealer(t, f)()

		time.Sleep(10 * time.Minute)
		synctest.Wait()

		if dials := f.dialTimes(); len(dials) != 1 {
			t.Fatalf("a slow but answering connection was replaced: %d dials", len(dials))
		}
	})
}

func TestDealerKeepsConnectionWhileCommandIsSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDealer(0)
		f.requestAt = time.Second
		f.blockMessagesAt = time.Second
		stop, d := runDealerWith(t, f)
		defer stop()
		handleCommands(d, 25*time.Second)
		msgs := holdMessages(d, 26*time.Second)

		time.Sleep(3 * time.Minute)
		synctest.Wait()

		if dials := f.dialTimes(); len(dials) != 1 {
			t.Fatalf("a live connection was replaced while a command was processed: %d dials", len(dials))
		}
		if replies := f.replies.Load(); replies != 1 {
			t.Fatalf("the slow command's reply was lost: %d replies", replies)
		}
		if got := msgs.Load(); got != dealerMessageChanSize+1 {
			t.Fatalf("messages were lost while receiver was busy: got %d, want %d", got, dealerMessageChanSize+1)
		}
		if n := f.log.count(stuckWarning); n != 0 {
			t.Fatalf("a command answered in 25 s was reported as stuck %d times", n)
		}
	})
}

func TestDealerReplacesSilentConnectionAfterSlowCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDealer(0)
		f.blockMessagesAt = time.Second
		stop, d := runDealerWith(t, f)
		defer stop()
		const handleFor = 25 * time.Second
		holdMessages(d, f.blockMessagesAt+handleFor)

		time.Sleep(2 * time.Second)
		synctest.Wait()
		f.cutCurrent()
		unblockedAt := time.Now().Add(f.blockMessagesAt + handleFor - 2*time.Second)

		time.Sleep(3 * time.Minute)
		synctest.Wait()

		dials := f.dialTimes()
		if len(dials) < 2 {
			t.Fatalf("the silent connection was never replaced (%d dial)", len(dials))
		}
		if dials[1].Before(unblockedAt) {
			t.Fatalf("the connection was replaced %s before the receiver unblocked", unblockedAt.Sub(dials[1]))
		}
		if took := dials[1].Sub(unblockedAt); took > 25*time.Second {
			t.Fatalf("the silent connection was replaced %s after the receiver unblocked, want at most 25s", took)
		}
	})
}

func TestDealerWarnsWhileReceiverIsStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDealer(0)
		f.blockMessagesAt = time.Second
		stop, d := runDealerWith(t, f)
		defer stop()
		const handleFor = 9 * time.Minute
		msgs := holdMessages(d, f.blockMessagesAt+handleFor)

		time.Sleep(10 * time.Minute)
		synctest.Wait()

		held := f.blockMessagesAt + handleFor
		want := int((held-pingInterval-stuckAfter)/stuckWarnInterval) + 1
		if n := f.log.count(stuckWarning); n != want {
			t.Fatalf("a receiver held for %s was reported %d times, want %d", handleFor, n, want)
		}
		if dials := f.dialTimes(); len(dials) != 1 {
			t.Fatalf("the connection was replaced while the receiver held recvLoop: %d dials", len(dials))
		}
		if got := msgs.Load(); got != dealerMessageChanSize+1 {
			t.Fatalf("messages were lost once the receiver returned: got %d, want %d", got, dealerMessageChanSize+1)
		}
	})
}
