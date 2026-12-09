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

func TestWriteDeadlineDoesNotInterruptReceive(t *testing.T) {
	local, remote := net.Pipe()
	defer local.Close()
	defer remote.Close()
	keyOut, keyIn := make([]byte, 32), bytes.Repeat([]byte{1}, 32)
	conn := newShannonConn(local, keyOut, keyIn)
	peer := newShannonConn(remote, keyIn, keyOut)
	received := make(chan error, 1)
	go func() {
		_, _, err := conn.receivePacket(context.Background())
		received <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := conn.sendPacket(ctx, PacketTypePing, []byte("blocked")); err == nil {
		t.Fatal("expected write deadline")
	}
	select {
	case err := <-received:
		t.Fatalf("receive stopped after write deadline: %v", err)
	default:
	}
	if err := peer.sendPacket(context.Background(), PacketTypeCountryCode, []byte("ok")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-received:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("receive did not complete")
	}
}
