//go:build test_unit && !android && !darwin && !js && !windows && !nintendosdk

package output

import (
	"errors"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
)

func TestALSAMixerFallbackClearsOwnership(t *testing.T) {
	out, err := newAlsaOutput(&NewOutputOptions{Log: &librespot.NullLogger{}, Mixer: "orpheus-nonexistent-mixer", Device: "null", SampleRate: 44100, ChannelCount: 2, VolumeUpdate: make(chan float32, 1)})
	if err != nil {
		t.Fatal(err)
	}
	if out.mixerHandle != nil || out.mixerElemHandle != nil || out.mixerEnabled {
		t.Fatal("failed mixer retained ownership")
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if out.pcmHandle != nil || out.mixerHandle != nil || out.mixerElemHandle != nil {
		t.Fatal("close retained ownership")
	}
}

func TestALSAPCMCloseClearsOwnership(t *testing.T) {
	reader := &pcmGate{started: make(chan struct{}), release: make(chan struct{}), next: make(chan struct{})}
	out, err := newAlsaOutput(&NewOutputOptions{Log: &librespot.NullLogger{}, Reader: reader, Device: "null", SampleRate: 44100, ChannelCount: 2, VolumeUpdate: make(chan float32, 1)})
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Resume(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reader.started:
	case <-time.After(2 * time.Second):
		t.Fatal("PCM read did not start")
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if out.pcmHandle != nil || out.mixerHandle != nil || out.mixerElemHandle != nil {
		t.Fatal("close retained handles")
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	close(reader.release)
}

type alsaFailingSource struct{}

var _ librespot.AudioSource = alsaFailingSource{}

func (alsaFailingSource) Read([]float32) (int, error) { return 0, nil }
func (alsaFailingSource) SetPositionMs(int64) error   { return nil }
func (alsaFailingSource) PositionMs() int64           { return 0 }
func (alsaFailingSource) Close() error                { return nil }

type alsaFailingReader struct {
	err       error
	source    librespot.AudioSource
	streamGen uint64
}

func (r alsaFailingReader) Read([]float32) (int, error) {
	return 0, r.err
}

func (r alsaFailingReader) ReadWithOrigin([]float32) ReadResult {
	return ReadResult{
		N:         0,
		Err:       r.err,
		Source:    r.source,
		StreamGen: r.streamGen,
	}
}

func TestALSAPCMClosedOnReadError(t *testing.T) {
	boom := errors.New("read failed")
	src := alsaFailingSource{}
	out, err := newAlsaOutput(&NewOutputOptions{
		Log:          &librespot.NullLogger{},
		Reader:       alsaFailingReader{err: boom, source: src, streamGen: 7},
		Device:       "null",
		SampleRate:   44100,
		ChannelCount: 2,
		VolumeUpdate: make(chan float32, 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()

	out.lock.Lock()
	genBefore := out.gen
	out.lock.Unlock()
	if err := out.Resume(); err != nil {
		t.Fatal(err)
	}

	var gotErr error
	select {
	case gotErr = <-out.Error():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ALSA read error")
	}
	if !errors.Is(gotErr, boom) {
		t.Fatalf("got error %v, want %v", gotErr, boom)
	}
	var identity StreamIdentity
	if !errors.As(gotErr, &identity) {
		t.Fatalf("expected tagged OutputError, got %T", gotErr)
	}
	gotSrc, gotGen := identity.StreamIdentity()
	if gotSrc != src || gotGen != 7 {
		t.Fatalf("stream identity = (%v, %d), want (%v, 7)", gotSrc, gotGen, src)
	}

	out.lock.Lock()
	pcmHandle := out.pcmHandle
	closed := out.closed
	genAfter := out.gen
	out.lock.Unlock()

	if pcmHandle != nil {
		t.Fatal("pcmHandle was not cleared after read error")
	}
	if !closed {
		t.Fatal("output was not marked closed after read error")
	}
	if genAfter < genBefore+2 {
		t.Fatalf("gen did not advance across setup and read error: before=%d after=%d", genBefore, genAfter)
	}
}
