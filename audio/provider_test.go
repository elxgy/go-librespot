//go:build test_unit

package audio_test

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/ap"
	"github.com/elxgy/go-librespot/audio"
	"github.com/stretchr/testify/require"
)

func TestRequestFailsWhenAccesspointIsClosed(t *testing.T) {
	accesspoint := ap.NewAccesspoint(&librespot.NullLogger{}, nil, "", context.Background())
	accesspoint.Close()

	provider := audio.NewAudioKeyProvider(&librespot.NullLogger{}, accesspoint, context.Background())

	_, err := provider.Request(context.Background(), nil, nil)
	require.ErrorIs(t, err, ap.ErrAccesspointClosed)
}

type fakeAccesspoint struct {
	done chan struct{}
	recv chan ap.Packet

	mu      sync.Mutex
	conn    ap.ConnID
	gen     chan struct{}
	silent  bool
	sentOn  []ap.ConnID
	dropped []ap.ConnID
}

func newFakeAccesspoint(silent bool) *fakeAccesspoint {
	return &fakeAccesspoint{
		done:   make(chan struct{}),
		recv:   make(chan ap.Packet, 8),
		gen:    make(chan struct{}),
		silent: silent,
	}
}

func (f *fakeAccesspoint) Done() <-chan struct{} { return f.done }

func (f *fakeAccesspoint) GenerationDone() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gen
}

func (f *fakeAccesspoint) Receive(...ap.PacketType) <-chan ap.Packet { return f.recv }

func (f *fakeAccesspoint) SendConnForGeneration(_ context.Context, generation <-chan struct{}, pktType ap.PacketType, payload []byte) (ap.ConnID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if generation != nil && generation != f.gen {
		return 0, ap.ErrAccesspointReconnected
	}

	f.sentOn = append(f.sentOn, f.conn)
	if pktType == ap.PacketTypeRequestKey && !f.silent {
		// file id, gid, sequence number, 0
		fileId, seq := payload[:16], payload[32:36]
		f.recv <- ap.Packet{Type: ap.PacketTypeAesKey, Payload: append(slices.Clone(seq), keyFor(fileId)...)}
	}
	return f.conn, nil
}

func (f *fakeAccesspoint) DropConn(id ap.ConnID) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.dropped = append(f.dropped, id)
	if id == f.conn {
		close(f.gen)
		f.gen = make(chan struct{})
		f.conn++
		f.silent = false
	}
}

func (f *fakeAccesspoint) close() { close(f.done) }

func keyFor(fileId []byte) []byte {
	key := slices.Clone(fileId)
	slices.Reverse(key)
	return key
}

var (
	testGid    = bytes.Repeat([]byte{0x11}, 16)
	testFileId = []byte("0123456789abcdef")
)

func TestKeyRequestIsRetriedOnANewConnectionWhenTheFirstWentSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		accesspoint := newFakeAccesspoint(true)
		defer accesspoint.close()
		provider := audio.NewAudioKeyProvider(&librespot.NullLogger{}, accesspoint, context.Background())

		start := time.Now()
		key, err := provider.Request(context.Background(), testGid, testFileId)
		require.NoError(t, err)
		require.Equal(t, keyFor(testFileId), key)
		require.LessOrEqual(t, time.Since(start), 5*time.Second)

		accesspoint.mu.Lock()
		defer accesspoint.mu.Unlock()
		require.Equal(t, []ap.ConnID{0}, accesspoint.dropped, "the silent connection was not dropped")
		require.Equal(t, []ap.ConnID{0, 1}, accesspoint.sentOn, "the request was not sent again on the new connection")
	})
}

func TestKeyRequestEndedByItsCallerKeepsTheConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		accesspoint := newFakeAccesspoint(true)
		defer accesspoint.close()
		provider := audio.NewAudioKeyProvider(&librespot.NullLogger{}, accesspoint, context.Background())

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := provider.Request(ctx, testGid, testFileId)
		require.ErrorIs(t, err, context.DeadlineExceeded)

		accesspoint.mu.Lock()
		defer accesspoint.mu.Unlock()
		require.Empty(t, accesspoint.dropped)
		require.Equal(t, []ap.ConnID{0}, accesspoint.sentOn)
	})
}

func TestKeyRequestRetryWaitsForAsyncReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		accesspoint := &asyncReplaceAP{
			done:   make(chan struct{}),
			recv:   make(chan ap.Packet, 8),
			gen:    make(chan struct{}),
			ready:  make(chan struct{}),
			silent: true,
		}
		defer close(accesspoint.done)
		provider := audio.NewAudioKeyProvider(&librespot.NullLogger{}, accesspoint, context.Background())

		start := time.Now()
		key, err := provider.Request(context.Background(), testGid, testFileId)
		require.NoError(t, err)
		require.Equal(t, keyFor(testFileId), key)
		require.Equal(t, 5*time.Second+200*time.Millisecond, time.Since(start))

		accesspoint.mu.Lock()
		defer accesspoint.mu.Unlock()
		require.Equal(t, []ap.ConnID{0}, accesspoint.dropped)
		require.Equal(t, []ap.ConnID{0, 1}, accesspoint.sentOn)
	})
}

type asyncReplaceAP struct {
	done  chan struct{}
	recv  chan ap.Packet
	ready chan struct{}

	mu        sync.Mutex
	conn      ap.ConnID
	gen       chan struct{}
	silent    bool
	replacing bool
	sentOn    []ap.ConnID
	dropped   []ap.ConnID
}

func (a *asyncReplaceAP) Done() <-chan struct{} { return a.done }

func (a *asyncReplaceAP) GenerationDone() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gen
}

func (a *asyncReplaceAP) Receive(...ap.PacketType) <-chan ap.Packet { return a.recv }

func (a *asyncReplaceAP) SendConnForGeneration(ctx context.Context, generation <-chan struct{}, pktType ap.PacketType, payload []byte) (ap.ConnID, error) {
	for {
		a.mu.Lock()
		if generation != nil && generation != a.gen {
			a.mu.Unlock()
			return 0, ap.ErrAccesspointReconnected
		}
		if a.replacing {
			ready := a.ready
			a.mu.Unlock()
			select {
			case <-ready:
				continue
			case <-a.done:
				return 0, ap.ErrAccesspointClosed
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		conn := a.conn
		a.sentOn = append(a.sentOn, conn)
		if pktType == ap.PacketTypeRequestKey && !a.silent {
			fileId, seq := payload[:16], payload[32:36]
			a.recv <- ap.Packet{Type: ap.PacketTypeAesKey, Payload: append(slices.Clone(seq), keyFor(fileId)...)}
		}
		a.mu.Unlock()
		return conn, nil
	}
}

func (a *asyncReplaceAP) DropConn(id ap.ConnID) {
	a.mu.Lock()
	a.dropped = append(a.dropped, id)
	if id != a.conn || a.replacing {
		a.mu.Unlock()
		return
	}
	a.replacing = true
	close(a.gen)
	a.mu.Unlock()

	go func() {
		time.Sleep(200 * time.Millisecond)
		a.mu.Lock()
		a.gen = make(chan struct{})
		a.conn++
		a.silent = false
		a.replacing = false
		close(a.ready)
		a.mu.Unlock()
	}()
}
