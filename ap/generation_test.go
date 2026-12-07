//go:build test_unit

package ap

import "testing"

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
