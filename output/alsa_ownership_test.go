//go:build test_unit && !android && !darwin && !js && !windows && !nintendosdk

package output

import (
	librespot "github.com/elxgy/go-librespot"
	"testing"
	"time"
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
