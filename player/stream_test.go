package player

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	librespot "github.com/elxgy/go-librespot"
	metadatapb "github.com/elxgy/go-librespot/proto/spotify/metadata"
)

type closeCounter struct {
	closed bool
}

func (c *closeCounter) Close() error {
	c.closed = true
	return nil
}

type errCloser struct {
	err error
}

func (e *errCloser) Close() error {
	return e.err
}

type testSource struct {
	closed bool
}

func (s *testSource) Read(p []float32) (int, error) { return 0, io.EOF }
func (s *testSource) Close() error {
	s.closed = true
	return nil
}
func (s *testSource) SetPositionMs(int64) error { return nil }
func (s *testSource) PositionMs() int64         { return 0 }

func TestStreamCloseClosesSourceAndClosers(t *testing.T) {
	src := &testSource{}
	c1 := &closeCounter{}
	c2 := &closeCounter{}
	s := &Stream{
		Source:  src,
		closers: []io.Closer{c1, c2},
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	if !src.closed {
		t.Error("expected Source to be closed")
	}
	if !c1.closed || !c2.closed {
		t.Error("expected all closers to be closed")
	}
}

func TestStreamCloseJoinsErrors(t *testing.T) {
	src := &testSource{}
	errA := errors.New("a")
	errB := errors.New("b")
	s := &Stream{
		Source:  src,
		closers: []io.Closer{&errCloser{err: errA}, &errCloser{err: errB}},
	}
	err := s.Close()
	if err == nil {
		t.Fatal("expected non-nil error from Close")
	}
	if !errors.Is(err, errA) || !errors.Is(err, errB) {
		t.Fatalf("expected joined errors to contain errA and errB, got %v", err)
	}
}

func TestStreamCloseIdempotent(t *testing.T) {
	src := &testSource{}
	c := &closeCounter{}
	s := &Stream{
		Source:  src,
		closers: []io.Closer{c},
	}
	_ = s.Close()
	_ = s.Close()
	if !src.closed || !c.closed {
		t.Fatal("expected Close to leave state closed after second call")
	}
}

func TestStreamCloseNilSafe(t *testing.T) {
	s := &Stream{}
	if err := s.Close(); err != nil {
		t.Fatalf("Close on empty Stream should not error, got %v", err)
	}
}

func TestStreamIsMatchesRequestedIdAfterRelink(t *testing.T) {
	// A relinked stream's media carries the alternative's gid while callers
	// keep asking with the id they requested.
	requested := librespot.SpotifyIdFromGid(librespot.SpotifyIdTypeTrack, bytes.Repeat([]byte{0x01}, 16))
	alt := librespot.SpotifyIdFromGid(librespot.SpotifyIdTypeTrack, bytes.Repeat([]byte{0x02}, 16))
	media := librespot.NewMediaFromTrack(&metadatapb.Track{Gid: alt.Id()})
	s := &Stream{RequestedId: requested, Media: media}

	if !s.Is(requested) {
		t.Fatal("stream must be recognized by the requested id after a relink")
	}
	if !s.Is(alt) {
		t.Fatal("stream must also be recognized by the media gid")
	}
	other := librespot.SpotifyIdFromGid(librespot.SpotifyIdTypeTrack, bytes.Repeat([]byte{0x03}, 16))
	if s.Is(other) {
		t.Fatal("stream must not match an unrelated id")
	}
}

type atomicCloser struct{ count atomic.Int32 }

func (c *atomicCloser) Close() error { c.count.Add(1); return nil }

func TestStreamCloseConcurrentOnlyOnce(t *testing.T) {
	c := &atomicCloser{}
	s := &Stream{closers: []io.Closer{c}}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { _ = s.Close() })
	}
	wg.Wait()
	if got := c.count.Load(); got != 1 {
		t.Fatalf("closer called %d times", got)
	}
}

type countedAudioSource struct{ count atomic.Int32 }

func (s *countedAudioSource) Read([]float32) (int, error) { return 0, io.EOF }
func (s *countedAudioSource) Close() error                { s.count.Add(1); return nil }
func (s *countedAudioSource) SetPositionMs(int64) error   { return nil }
func (s *countedAudioSource) PositionMs() int64           { return 0 }

func TestDetachedStreamClosesSourceAndOwnedResourcesOnce(t *testing.T) {
	underlying := &countedAudioSource{}
	resource := &atomicCloser{}
	stream := &Stream{Source: &closeOnceSource{AudioSource: underlying}, closers: []io.Closer{resource}}
	switcher := NewSwitchingAudioSource(0)
	switcher.SetPrimary(stream.Source)
	switcher.SetPrimary(&countedAudioSource{})
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { _ = stream.Close() })
	}
	wg.Wait()
	_ = switcher.Close()
	if got := underlying.count.Load(); got != 1 {
		t.Fatalf("decoder closed %d times", got)
	}
	if got := resource.count.Load(); got != 1 {
		t.Fatalf("resource closed %d times", got)
	}
}
