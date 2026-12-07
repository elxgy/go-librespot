//go:build test_unit

package ap

import (
	"context"
	"errors"
	librespot "github.com/elxgy/go-librespot"
	"testing"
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
