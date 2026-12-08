package dealer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/coder/websocket"
	librespot "github.com/elxgy/go-librespot"
)

const (
	pingInterval = 30 * time.Second
	timeout      = 10 * time.Second

	dealerMessageChanSize = 16
	dealerReplyTimeout    = 30 * time.Second
	dealerMaxRequests     = 32
)

var ErrDealerClosed = errors.New("dealer closed")

type Dealer struct {
	log librespot.Logger

	// baseCtx is the session-scoped context. ctx is derived from it and
	// canceled on Close, so session shutdown and dealer shutdown both bound
	// connect/reconnect and in-flight websocket I/O.
	baseCtx context.Context
	ctx     context.Context
	cancel  context.CancelFunc

	client *http.Client

	addr        librespot.GetAddressFunc
	accessToken librespot.GetLogin5TokenFunc

	conn *websocket.Conn
	life *dealerConnection

	done         chan struct{}
	closeOnce    sync.Once
	recvLoopOnce sync.Once
	lastPong     time.Time
	lastPongLock sync.Mutex

	// connMu protects conn pointer state.
	connMu sync.RWMutex

	messageReceivers     []messageReceiver
	messageReceiversLock sync.RWMutex

	requestReceivers     map[string]requestReceiver
	requestReceiversLock sync.RWMutex
	requestSlots         chan struct{}
	requestWG            sync.WaitGroup
}

type dealerReply struct {
	key     string
	success bool
}

type dealerConnection struct {
	mu      sync.Mutex
	valid   bool
	ctx     context.Context
	cancel  context.CancelFunc
	conn    *websocket.Conn
	replies chan dealerReply
}

func (d *Dealer) newConnection(conn *websocket.Conn) *dealerConnection {
	ctx, cancel := context.WithCancel(d.ctx)
	life := &dealerConnection{valid: true, ctx: ctx, cancel: cancel, conn: conn, replies: make(chan dealerReply, dealerMaxRequests)}
	if conn != nil {
		go d.replyLoop(life)
	}
	return life
}

func (life *dealerConnection) invalidate() {
	life.mu.Lock()
	if life.valid {
		life.valid = false
		life.cancel()
	}
	life.mu.Unlock()
}

func (d *Dealer) queueReply(life *dealerConnection, key string, success bool) {
	select {
	case <-life.ctx.Done():
	case life.replies <- dealerReply{key: key, success: success}:
	default:
		d.log.Warn("dealer reply queue is full; closing connection")
		life.invalidate()
		if life.conn != nil {
			_ = life.conn.CloseNow()
		}
	}
}

func (d *Dealer) replyLoop(life *dealerConnection) {
	for {
		select {
		case <-life.ctx.Done():
			return
		case reply := <-life.replies:
			body, err := json.Marshal(Reply{Type: "reply", Key: reply.key, Payload: struct {
				Success bool `json:"success"`
			}{Success: reply.success}})
			if err == nil {
				ctx, cancel := context.WithTimeout(life.ctx, timeout)
				err = life.conn.Write(ctx, websocket.MessageText, body)
				cancel()
			}
			if err != nil {
				if life.ctx.Err() == nil {
					d.log.WithError(err).Warn("failed sending dealer reply; closing connection")
				}
				life.invalidate()
				_ = life.conn.CloseNow()
				return
			}
		}
	}
}

func NewDealer(log librespot.Logger, client *http.Client, dealerAddr librespot.GetAddressFunc, accessToken librespot.GetLogin5TokenFunc, baseCtx context.Context) *Dealer {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(baseCtx)
	return &Dealer{
		client: &http.Client{
			Transport:     client.Transport,
			CheckRedirect: client.CheckRedirect,
			Jar:           client.Jar,
			Timeout:       timeout,
		},
		log:              log,
		baseCtx:          baseCtx,
		ctx:              ctx,
		cancel:           cancel,
		addr:             dealerAddr,
		accessToken:      accessToken,
		done:             make(chan struct{}),
		requestReceivers: map[string]requestReceiver{},
		requestSlots:     make(chan struct{}, dealerMaxRequests),
	}
}

func (d *Dealer) Connect(ctx context.Context) error {
	d.connMu.Lock()
	defer d.connMu.Unlock()

	select {
	case <-d.done:
		return ErrDealerClosed
	default:
	}

	if d.conn != nil {
		d.log.Debugf("dealer connection already opened")
		return nil
	}

	return d.connect(ctx)
}

func (d *Dealer) connect(ctx context.Context) error {
	accessToken, err := d.accessToken(ctx, false)
	if err != nil {
		return fmt.Errorf("failed obtaining dealer access token: %w", err)
	}

	addr := d.addr(ctx)
	if conn, _, err := websocket.Dial(ctx, fmt.Sprintf("wss://%s/?access_token=%s", addr, accessToken), &websocket.DialOptions{
		HTTPClient: d.client,
		HTTPHeader: http.Header{
			"User-Agent": []string{librespot.UserAgent()},
		},
	}); err != nil {
		return err
	} else {
		if d.conn != nil {
			_ = d.conn.Close(websocket.StatusServiceRestart, "")
		}

		// we assign to d.conn after because if Dial fails we'll have a nil d.conn which we don't want
		d.conn = conn
		d.life = d.newConnection(conn)
		d.log.Debug(fmt.Sprintf("connected to %s", addr))
	}

	// remove the read limit
	d.conn.SetReadLimit(math.MaxUint32)

	return nil
}

func (d *Dealer) Close() {
	d.closeOnce.Do(func() {
		close(d.done)

		d.cancel()
		d.closeConn(websocket.StatusGoingAway)
	})
}

func (d *Dealer) startReceiving() {
	d.recvLoopOnce.Do(func() {
		d.log.Tracef("starting dealer recv loop")
		d.resetPongDeadline()
		go d.pingTicker()
		go d.recvLoop()
	})
}

func (d *Dealer) pingTicker() {
	ticker := time.NewTicker(pingInterval)

loop:
	for {
		select {
		case <-d.done:
			break loop
		case <-ticker.C:
			timePassed := d.timeSinceLastPong()
			if timePassed > pingInterval+timeout {
				d.log.Errorf("did not receive last pong from dealer, %.0fs passed", timePassed.Seconds())

				// closing the connection should make the read on the "recvLoop" fail,
				// continue hoping for a new connection
				d.closeConn(websocket.StatusServiceRestart)
				continue
			}

			ctx, cancel := context.WithTimeout(d.ctx, timeout)
			conn, err := d.writeConn(ctx, websocket.MessageText, []byte("{\"type\":\"ping\"}"))
			cancel()
			d.log.Tracef("sent dealer ping")

			if err != nil {
				select {
				case <-d.done:
					break loop
				default:
				}

				d.log.WithError(err).Warnf("failed sending dealer ping")

				// closing the connection should make the read on the "recvLoop" fail,
				// continue hoping for a new connection
				d.closeConnRef(conn, websocket.StatusServiceRestart)
				continue
			}
		}
	}

	ticker.Stop()
}

func (d *Dealer) recvLoop() {
	d.connMu.RLock()
	life := d.life
	d.connMu.RUnlock()
	if life == nil {
		d.log.Error("dealer receiver started without a connection")
		d.Close()
		return
	}
loop:
	for {
		select {
		case <-d.done:
			break loop
		default:
			// no need to hold the connMu since reconnection happens in this routine
			msgType, messageBytes, err := life.conn.Read(life.ctx)

			// don't log closed error if we're shutting down
			if err != nil {
				select {
				case <-d.done:
					if websocket.CloseStatus(err) == websocket.StatusGoingAway {
						d.log.Debugf("dealer connection closed")
					}
					break loop
				default:
				}

				d.log.WithError(err).Errorf("failed receiving dealer message")
				break loop
			} else if msgType != websocket.MessageText {
				d.log.WithError(err).Warnf("unsupported message type: %v, len: %d", msgType, len(messageBytes))
				continue
			}

			var message RawMessage
			if err := json.Unmarshal(messageBytes, &message); err != nil {
				d.log.WithError(err).Error("failed unmarshalling dealer message")
				break loop
			}

			switch message.Type {
			case "message":
				d.handleMessage(&message)
				break
			case "request":
				d.handleRequestForConnection(&message, life)
				break
			case "ping":
				// we never receive ping messages
				break
			case "pong":
				d.lastPongLock.Lock()
				d.lastPong = time.Now()
				d.lastPongLock.Unlock()
				d.log.Tracef("received dealer pong")
				break
			default:
				d.log.Warnf("unknown dealer message type: %s", message.Type)
				break
			}
		}
	}

	// always invalidate before attempting a replacement
	life.invalidate()
	d.closeConnRef(life.conn, websocket.StatusInternalError)

	// if we shouldn't stop, try to reconnect
	select {
	case <-d.done:
	default:
		d.connMu.Lock()
		if err := backoff.Retry(d.reconnect, backoff.WithContext(backoff.WithMaxRetries(backoff.NewExponentialBackOff(), 5), d.ctx)); err != nil {
			d.log.WithError(err).Errorf("failed reconnecting dealer")
			d.connMu.Unlock()

			// something went very wrong, give up
			d.Close()
		} else {
			d.connMu.Unlock()

			// reconnection was successful, do not close receivers
			return
		}
	}

	d.requestWG.Wait()
	d.requestReceiversLock.RLock()
	for _, recv := range d.requestReceivers {
		close(recv.c)
	}
	d.requestReceiversLock.RUnlock()

	d.messageReceiversLock.RLock()
	for _, recv := range d.messageReceivers {
		close(recv.c)
	}
	d.messageReceiversLock.RUnlock()

	d.log.Debugf("dealer recv loop stopped")
}

func (d *Dealer) reconnect() error {
	ctx, cancel := context.WithTimeout(d.ctx, 30*time.Second)
	defer cancel()
	if err := d.connect(ctx); err != nil {
		return err
	}

	d.resetPongDeadline()
	// restart the recv loop
	go d.recvLoop()

	d.log.Debugf("re-established dealer connection")
	return nil
}

func (d *Dealer) resetPongDeadline() {
	d.lastPongLock.Lock()
	d.lastPong = time.Now().Add(pingInterval)
	d.lastPongLock.Unlock()
}

func (d *Dealer) timeSinceLastPong() time.Duration {
	d.lastPongLock.Lock()
	defer d.lastPongLock.Unlock()
	return time.Since(d.lastPong)
}

func (d *Dealer) closeConn(status websocket.StatusCode) {
	d.connMu.RLock()
	conn := d.conn
	d.connMu.RUnlock()

	d.closeConnRef(conn, status)
}

func (d *Dealer) closeConnRef(conn *websocket.Conn, status websocket.StatusCode) {
	if conn != nil {
		_ = conn.Close(status, "")
	}
}

func (d *Dealer) writeConn(ctx context.Context, typ websocket.MessageType, payload []byte) (*websocket.Conn, error) {
	d.connMu.RLock()
	select {
	case <-d.done:
		d.connMu.RUnlock()
		return nil, ErrDealerClosed
	default:
	}

	conn := d.conn
	d.connMu.RUnlock()

	if conn == nil {
		return nil, fmt.Errorf("dealer connection not established")
	}

	err := conn.Write(ctx, typ, payload)
	if err != nil {
		select {
		case <-d.done:
			return conn, ErrDealerClosed
		default:
		}
	}

	return conn, err
}

func (d *Dealer) readConn(ctx context.Context) (websocket.MessageType, []byte, error) {
	d.connMu.RLock()
	select {
	case <-d.done:
		d.connMu.RUnlock()
		return 0, nil, ErrDealerClosed
	default:
	}

	conn := d.conn
	d.connMu.RUnlock()

	if conn == nil {
		return 0, nil, fmt.Errorf("dealer connection not established")
	}

	return conn.Read(ctx)
}
