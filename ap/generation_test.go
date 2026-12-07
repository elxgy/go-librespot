//go:build test_unit

package ap

import (
	"bytes"
	"context"
	"errors"
	librespot "github.com/elxgy/go-librespot"
	"net"
	"testing"
	"time"
)

func TestConnectionGeneration(t *testing.T) {
	p := &Accesspoint{}
	old := p.GenerationDone()
	p.invalidateGeneration()
	select {
	case <-old:
	default:
		t.Fatal("old generation remains live")
	}
	select {
	case <-p.GenerationDone():
	default:
		t.Fatal("reconnecting generation remains live")
	}
	p.invalidateGeneration()
	p.renewGeneration()
	select {
	case <-p.GenerationDone():
		t.Fatal("new generation already closed")
	default:
	}
}

func TestSendRejectsReplacedGeneration(t *testing.T) {
	p := NewAccesspoint(&librespot.NullLogger{}, nil, "", context.Background())
	defer p.Close()
	old := p.GenerationDone()
	p.invalidateGeneration()
	p.renewGeneration()
	if err := p.SendForGeneration(context.Background(), old, PacketTypePing, nil); !errors.Is(err, ErrAccesspointReconnected) {
		t.Fatalf("got %v, want replacement error", err)
	}
}

func TestSlowObserverDoesNotBlockAudioKey(t *testing.T) {
	local, remote := net.Pipe()
	a := NewAccesspoint(&librespot.NullLogger{}, nil, "", context.Background())
	a.conn = local
	keyOut, keyIn := make([]byte, 32), bytes.Repeat([]byte{1}, 32)
	a.encConn = newShannonConn(local, keyOut, keyIn)
	sender := newShannonConn(remote, keyIn, keyOut)
	_ = a.Receive(PacketTypeCountryCode)
	keys := a.Receive(PacketTypeAesKey)
	done := make(chan error, 1)
	go func() {
		for i := 0; i < recvChanSize+1; i++ {
			if err := sender.sendPacket(context.Background(), PacketTypeCountryCode, []byte("x")); err != nil {
				done <- err
				return
			}
		}
		done <- sender.sendPacket(context.Background(), PacketTypeAesKey, []byte("key"))
	}()
	select {
	case pkt := <-keys:
		if string(pkt.Payload) != "key" {
			t.Fatalf("unexpected key payload %q", pkt.Payload)
		}
	case <-time.After(time.Second):
		t.Fatal("key delivery blocked behind observer")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	a.Close()
	_ = remote.Close()
}
