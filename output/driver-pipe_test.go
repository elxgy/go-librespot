//go:build test_unit

package output

import (
	"encoding/binary"
	"io"
	"math"
	"os"
	"sync"
	"testing"
	"time"
)

type gatedPipeReader struct {
	mu            sync.Mutex
	calls         int
	firstStarted  chan struct{}
	firstRelease  chan struct{}
	secondStart   chan struct{}
	secondRelease chan struct{}
}

func (r *gatedPipeReader) Read([]float32) (int, error) {
	r.mu.Lock()
	r.calls++
	call := r.calls
	r.mu.Unlock()
	switch call {
	case 1:
		close(r.firstStarted)
		<-r.firstRelease
		return 0, io.EOF
	case 2:
		close(r.secondStart)
		<-r.secondRelease
		return 0, nil
	default:
		return 0, nil
	}
}

func TestPipeLateEOFDoesNotPauseResumedPlayback(t *testing.T) {
	file, err := os.OpenFile("/dev/null", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	reader := &gatedPipeReader{
		firstStarted:  make(chan struct{}),
		firstRelease:  make(chan struct{}),
		secondStart:   make(chan struct{}),
		secondRelease: make(chan struct{}),
	}
	out := &pipeOutput{
		reader:    reader,
		file:      file,
		volume:    1,
		err:       make(chan error, 1),
		transform: func(in []float32, _ []byte) int { return len(in) * 4 },
	}
	out.cond = sync.NewCond(&out.lock)
	done := make(chan struct{})
	go func() {
		out.outputLoop()
		close(done)
	}()

	select {
	case <-reader.firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first pipe read did not start")
	}
	if err := out.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := out.Resume(); err != nil {
		t.Fatal(err)
	}
	close(reader.firstRelease)

	select {
	case <-reader.secondStart:
	case <-time.After(time.Second):
		t.Fatal("late EOF paused playback after Resume")
	}
	out.lock.Lock()
	paused := out.paused
	out.lock.Unlock()
	if paused {
		t.Fatal("pipe output is paused after the stale EOF")
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	close(reader.secondRelease)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("pipe output loop did not stop")
	}
}

func s16(t *testing.T, in []float32) []int16 {
	t.Helper()

	transform, err := newPipeTransform("s16le")
	if err != nil {
		t.Fatalf("newPipeTransform: %v", err)
	}

	buf := make([]byte, len(in)*2)
	if n := transform(in, buf); n != len(in)*2 {
		t.Fatalf("transform wrote %d bytes, want %d", n, len(in)*2)
	}

	out := make([]int16, len(in))
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(buf[i*2:]))
	}
	return out
}

func s32(t *testing.T, in []float32) []int32 {
	t.Helper()

	transform, err := newPipeTransform("s32le")
	if err != nil {
		t.Fatalf("newPipeTransform: %v", err)
	}

	buf := make([]byte, len(in)*4)
	if n := transform(in, buf); n != len(in)*4 {
		t.Fatalf("transform wrote %d bytes, want %d", n, len(in)*4)
	}

	out := make([]int32, len(in))
	for i := range out {
		out[i] = int32(binary.LittleEndian.Uint32(buf[i*4:]))
	}
	return out
}

func TestPipeTransformS16LEBounds(t *testing.T) {
	cases := []struct {
		in   float32
		want int16
	}{
		{0, 0},
		{0.5, 16384},
		{-0.5, -16384},
		{maxSampleValueS16, 32767},
		{1, 32767},
		{1.0001, 32767},
		{1.02, 32767},
		{2, 32767},
		{100, 32767},
		{float32(math.Inf(1)), 32767},
		{-1, -32768},
		{-1.02, -32768},
		{-2, -32768},
		{float32(math.Inf(-1)), -32768},
	}

	for _, c := range cases {
		if got := s16(t, []float32{c.in})[0]; got != c.want {
			t.Errorf("s16le(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestPipeTransformS32LEBounds(t *testing.T) {
	cases := []struct {
		in   float32
		want int32
	}{
		{0, 0},
		{0.5, 1073741823},
		{1, 2147483647},
		{1.02, 2147483647},
		{100, 2147483647},
		{-1, -2147483647},
		{-1.02, -2147483647},
		{-100, -2147483647},
	}

	for _, c := range cases {
		if got := s32(t, []float32{c.in})[0]; got != c.want {
			t.Errorf("s32le(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

// A wrap shows up as a non-monotonic step.
func TestPipeTransformMonotonic(t *testing.T) {
	const steps = 4001

	in := make([]float32, steps)
	for i := range in {
		in[i] = -2 + 4*float32(i)/float32(steps-1)
	}

	out := s16(t, in)
	for i := 1; i < len(out); i++ {
		if out[i] < out[i-1] {
			t.Fatalf("non-monotonic at %v -> %v: %d -> %d (wrapped)",
				in[i-1], in[i], out[i-1], out[i])
		}
	}

	if out[0] != -32768 || out[len(out)-1] != 32767 {
		t.Errorf("sweep endpoints = %d..%d, want -32768..32767", out[0], out[len(out)-1])
	}
}

func TestPipeTransformInRangeUnchanged(t *testing.T) {
	const steps = 2001

	in := make([]float32, steps)
	for i := range in {
		in[i] = -1 + 2*maxSampleValueS16*float32(i)/float32(steps-1)
	}

	out := s16(t, in)
	for i, v := range in {
		if want := int16(v * 32768); out[i] != want {
			t.Errorf("s16le(%v) = %d, want %d (unclamped path changed)", v, out[i], want)
		}
	}
}

func TestPipeTransformUnknownFormat(t *testing.T) {
	if _, err := newPipeTransform("s24le"); err == nil {
		t.Fatal("expected an error for an unsupported format")
	}
}

type pcmGate struct {
	started, release, next chan struct{}
	once                   sync.Once
}

func (g *pcmGate) Read(p []float32) (int, error) {
	first := false
	g.once.Do(func() { first = true; close(g.started) })
	if first {
		<-g.release
		p[0] = 0.5
		return 1, nil
	}
	close(g.next)
	<-g.release
	return 0, io.EOF
}

func TestPipeInFlightPCMRespectsDiscardBoundary(t *testing.T) {
	for _, action := range []string{"resume", "drop", "close"} {
		t.Run(action, func(t *testing.T) {
			path := t.TempDir() + "/samples"
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			reader := &pcmGate{started: make(chan struct{}), release: make(chan struct{}), next: make(chan struct{})}
			transform, _ := newPipeTransform("f32le")
			out := &pipeOutput{reader: reader, file: f, volume: 1, err: make(chan error, 1), transform: transform}
			out.cond = sync.NewCond(&out.lock)
			done := make(chan struct{})
			go func() { out.outputLoop(); close(done) }()
			<-reader.started
			switch action {
			case "resume":
				err = out.Resume()
			case "drop":
				err = out.Drop()
			case "close":
				err = out.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			close(reader.release)
			if action != "close" {
				select {
				case <-reader.next:
				case <-time.After(time.Second):
					t.Fatal("next read stalled")
				}
				out.Close()
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("output did not stop")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if action == "resume" && (len(data) != 4 || math.Float32frombits(binary.LittleEndian.Uint32(data)) != 0.5) {
				t.Fatalf("resumed PCM = %v", data)
			}
			if action != "resume" && len(data) != 0 {
				t.Fatalf("discarded PCM written: %v", data)
			}
		})
	}
}
