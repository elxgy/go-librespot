//go:build test_unit

package player

import (
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/output"
)

// recordingOutput is a fake output.Output that records call order. Drop also
// snapshots which source was primary when it ran, so tests can prove Drop
// executes before source.SetPrimary swaps in the new track.
type recordingOutput struct {
	mu    sync.Mutex
	calls []string

	// source is the SwitchingAudioSource manageLoop passed as the reader when
	// creating this output; captured by the newOutput hook.
	source *SwitchingAudioSource

	// dropPrimary records, once per Drop() call, the primary source observed
	// right before the flush.
	dropPrimary []librespot.AudioSource
}

func (o *recordingOutput) record(name string) {
	o.mu.Lock()
	o.calls = append(o.calls, name)
	o.mu.Unlock()
}

func (o *recordingOutput) Pause() error  { o.record("Pause"); return nil }
func (o *recordingOutput) Resume() error { o.record("Resume"); return nil }

func (o *recordingOutput) Drop() error {
	var cur librespot.AudioSource
	if o.source != nil {
		o.source.cond.L.Lock()
		cur = o.source.source[o.source.which]
		o.source.cond.L.Unlock()
	}

	o.mu.Lock()
	o.calls = append(o.calls, "Drop")
	o.dropPrimary = append(o.dropPrimary, cur)
	o.mu.Unlock()
	return nil
}

func (o *recordingOutput) DelayMs() (int64, error) { return 0, nil }
func (o *recordingOutput) SetVolume(float32)       {}
func (o *recordingOutput) Error() <-chan error     { return make(chan error) }
func (o *recordingOutput) Close() error            { o.record("Close"); return nil }
func (o *recordingOutput) Closed() bool            { return false }

// snapshot returns a copy of the recorded calls so far, safe to inspect
// without racing the manage loop.
func (o *recordingOutput) snapshot() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.calls...)
}

// newTestPlayer builds a Player driven by manageLoop with newOutput wired to
// the given recordingOutput, bypassing NewPlayer (which requires a real
// spclient/session) since manageLoop only touches p.log, p.cmd, p.ev,
// p.done, p.crossfadeSamples and p.newOutput.
func newTestPlayer(t *testing.T, out *recordingOutput) *Player {
	t.Helper()

	p := &Player{
		log:     &librespot.NullLogger{},
		cmd:     make(chan playerCmd),
		ev:      make(chan Event, 128),
		done:    make(chan struct{}),
		closing: make(chan struct{}),
		newOutput: func(reader librespot.Float32Reader, volume float32) (output.Output, error) {
			out.source = reader.(*SwitchingAudioSource)
			return out, nil
		},
	}

	go p.manageLoop()
	t.Cleanup(p.Close)

	return p
}

func lastIndex(s []string, v string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == v {
			return i
		}
	}
	return -1
}

// TestLoadDropFlushesBeforeSourceSwitch locks in the issue #292 fix: on a
// track-load command with drop=true, the output must be flushed (Drop) while
// the previous track is still primary, before source.SetPrimary swaps in the
// new one. Flushing afterwards raced with the new source being read into the
// buffer, clipping the first samples of the incoming track; the pulse restart
// inside Drop also wedged manageLoop on a stalled pulse server.
func TestLoadDropFlushesBeforeSourceSwitch(t *testing.T) {
	a := rampSource(100, 0, 0)
	b := rampSource(100, 1000, 0)

	out := &recordingOutput{}
	p := newTestPlayer(t, out)

	if err := p.SetPrimaryStream(a, false, false); err != nil {
		t.Fatalf("initial load failed: %v", err)
	}
	if err := p.SetPrimaryStream(b, false, true); err != nil {
		t.Fatalf("drop load failed: %v", err)
	}

	calls := out.snapshot()

	out.mu.Lock()
	dropPrimary := append([]librespot.AudioSource(nil), out.dropPrimary...)
	out.mu.Unlock()

	// Only the second load requested a drop, so exactly one Drop call should
	// have been recorded.
	if len(dropPrimary) != 1 {
		t.Fatalf("expected exactly one Drop call, got %d (calls=%v)", len(dropPrimary), calls)
	}
	if dropPrimary[0] != librespot.AudioSource(a) {
		t.Fatalf("expected Drop to observe 'a' still primary (i.e. run before the switch to 'b'), got %v", dropPrimary[0])
	}

	// Sanity: by the time the command returned, the switch had happened.
	out.source.cond.L.Lock()
	cur := out.source.source[out.source.which]
	out.source.cond.L.Unlock()
	if cur != librespot.AudioSource(b) {
		t.Fatalf("expected primary source to be 'b' after the load completed, got %v", cur)
	}
}

// TestSeekResumesOnlyWhilePlaying locks in the seek behavior change: Drop no
// longer self-restarts the stream, so a seek while playing must explicitly
// call Resume after Drop, but a seek while paused must not resume playback.
func TestSeekResumesOnlyWhilePlaying(t *testing.T) {
	a := rampSource(1000, 0, 0)

	out := &recordingOutput{}
	p := newTestPlayer(t, out)

	if err := p.SetPrimaryStream(a, false, false); err != nil {
		t.Fatalf("load failed: %v", err)
	}

	// Seek while playing: Resume must immediately follow Drop.
	if err := p.SeekMs(500); err != nil {
		t.Fatalf("seek while playing failed: %v", err)
	}

	calls := out.snapshot()
	dropIdx, resumeIdx := lastIndex(calls, "Drop"), lastIndex(calls, "Resume")
	if dropIdx == -1 || resumeIdx != dropIdx+1 {
		t.Fatalf("expected Resume to immediately follow Drop while playing, got calls=%v", calls)
	}

	// Pause, then seek again: this time Resume must NOT be called.
	if err := p.Pause(); err != nil {
		t.Fatalf("pause failed: %v", err)
	}
	preSeekLen := len(out.snapshot())

	if err := p.SeekMs(700); err != nil {
		t.Fatalf("seek while paused failed: %v", err)
	}

	callsAfter := out.snapshot()[preSeekLen:]
	if slices.Contains(callsAfter, "Resume") {
		t.Fatalf("seek while paused must not resume playback, got calls=%v", callsAfter)
	}
	if !slices.Contains(callsAfter, "Drop") {
		t.Fatalf("expected Drop during a paused seek, got calls=%v", callsAfter)
	}
}

func TestCloseUnblocksFullEventChannel(t *testing.T) {
	p := newTestPlayer(t, &recordingOutput{})
	for range cap(p.ev) {
		p.ev <- Event{Type: EventTypePlay}
	}
	p.Stop()
	done := make(chan struct{})
	go func() { p.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("close blocked behind full event channel")
	}
}

func TestCloseRacesSecondaryPrefetch(t *testing.T) {
	p := newTestPlayer(t, &recordingOutput{})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { p.SetSecondaryStream(&countedAudioSource{}) })
	}
	wg.Go(p.Close)
	wg.Wait()
	if err := p.Play(); !errors.Is(err, ErrPlayerClosed) {
		t.Fatalf("got %v, want closed player", err)
	}
}

func TestEventsCarryStreamGen(t *testing.T) {
	out := &recordingOutput{}
	p := newTestPlayer(t, out)

	if gen := p.StreamGen(); gen != 0 {
		t.Fatalf("nothing set yet, got generation %d", gen)
	}

	if err := p.SetPrimaryStream(rampSource(100, 0, 0), false, false); err != nil {
		t.Fatalf("initial load failed: %v", err)
	}
	first := p.StreamGen()
	if first != 1 {
		t.Fatalf("first stream should be generation 1, got %d", first)
	}
	if ev := <-p.Receive(); ev.Type != EventTypePlay || ev.StreamGen != first {
		t.Fatalf("expected play from generation %d, got %+v", first, ev)
	}

	if err := p.Pause(); err != nil {
		t.Fatalf("pause failed: %v", err)
	}
	if ev := <-p.Receive(); ev.Type != EventTypePause || ev.StreamGen != first {
		t.Fatalf("expected pause from generation %d, got %+v", first, ev)
	}

	if err := p.Play(); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if ev := <-p.Receive(); ev.Type != EventTypeResume || ev.StreamGen != first {
		t.Fatalf("expected resume from generation %d, got %+v", first, ev)
	}

	// Setting a secondary stream must not advance the primary generation.
	p.SetSecondaryStream(rampSource(100, 500, 0))
	if gen := p.StreamGen(); gen != first {
		t.Fatalf("secondary should not advance generation, got %d", gen)
	}

	if err := p.SetPrimaryStream(rampSource(100, 1000, 0), true, false); err != nil {
		t.Fatalf("second load failed: %v", err)
	}
	second := p.StreamGen()
	if second != first+1 {
		t.Fatalf("second stream should be generation %d, got %d", first+1, second)
	}
	if ev := <-p.Receive(); ev.Type != EventTypePause || ev.StreamGen != second {
		t.Fatalf("expected pause from generation %d, got %+v", second, ev)
	}

	p.Stop()
	if ev := <-p.Receive(); ev.Type != EventTypeStop || ev.StreamGen != second {
		t.Fatalf("expected stop from generation %d, got %+v", second, ev)
	}
}

type controllableOutput struct {
	mu       sync.Mutex
	closed   bool
	closedCh chan struct{}
	closeOne sync.Once
	errCh    chan error
	reader   librespot.Float32Reader
}

func (o *controllableOutput) Pause() error            { return nil }
func (o *controllableOutput) Resume() error           { return nil }
func (o *controllableOutput) Drop() error             { return nil }
func (o *controllableOutput) DelayMs() (int64, error) { return 0, nil }
func (o *controllableOutput) SetVolume(float32)       {}
func (o *controllableOutput) Error() <-chan error     { return o.errCh }
func (o *controllableOutput) Close() error {
	o.mu.Lock()
	o.closed = true
	o.mu.Unlock()
	o.closeOne.Do(func() { close(o.closedCh) })
	return nil
}
func (o *controllableOutput) Closed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.closed
}

func readUntilDone(t *testing.T, r librespot.Float32Reader) error {
	t.Helper()
	buf := make([]float32, 64)
	for {
		_, err := r.Read(buf)
		if err != nil {
			return err
		}
	}
}

func waitOutputClosed(t *testing.T, out *controllableOutput) {
	t.Helper()
	select {
	case <-out.closedCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for manageLoop to close output")
	}
}

func newControllablePlayer(t *testing.T, crossfadeSamples int) (*Player, func() []*controllableOutput) {
	t.Helper()
	var (
		mu      sync.Mutex
		outputs []*controllableOutput
	)
	p := &Player{
		log:              &librespot.NullLogger{},
		cmd:              make(chan playerCmd),
		ev:               make(chan Event, 128),
		done:             make(chan struct{}),
		closing:          make(chan struct{}),
		crossfadeSamples: crossfadeSamples,
		newOutput: func(reader librespot.Float32Reader, _ float32) (output.Output, error) {
			out := &controllableOutput{
				closedCh: make(chan struct{}),
				errCh:    make(chan error, 1),
				reader:   reader,
			}
			mu.Lock()
			outputs = append(outputs, out)
			mu.Unlock()
			return out, nil
		},
	}
	go p.manageLoop()
	t.Cleanup(p.Close)
	return p, func() []*controllableOutput {
		mu.Lock()
		defer mu.Unlock()
		return append([]*controllableOutput(nil), outputs...)
	}
}

func waitForOutputCount(t *testing.T, snapshot func() []*controllableOutput, count int) []*controllableOutput {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		outputs := snapshot()
		if len(outputs) >= count {
			return outputs
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d outputs", count)
	return nil
}

func TestLateOutputEOFAndErrorDoNotRetireReplacement(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  func(librespot.AudioSource, uint64) error
	}{
		{
			name: "eof",
			err: func(source librespot.AudioSource, generation uint64) error {
				return &SourceError{Source: source, StreamGen: generation, CompletionID: 91, Err: io.EOF}
			},
		},
		{
			name: "error",
			err: func(source librespot.AudioSource, generation uint64) error {
				return &SourceError{Source: source, StreamGen: generation, Err: errors.New("late decoder failure")}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, outputs := newControllablePlayer(t, 0)
			oldSource := rampSource(2048, 0, 0)
			if err := p.SetPrimaryStream(oldSource, false, false); err != nil {
				t.Fatal(err)
			}
			oldGen := p.StreamGen()
			<-p.Receive()
			oldOutput := outputs()[0]

			newSource := rampSource(4096, 10000, 0)
			if err := p.SetPrimaryStream(newSource, false, false); err != nil {
				t.Fatal(err)
			}
			newGen := p.StreamGen()
			<-p.Receive()

			oldOutput.errCh <- tc.err(oldSource, oldGen)
			waitOutputClosed(t, oldOutput)
			currentOutputs := waitForOutputCount(t, outputs, 2)
			if currentOutputs[1].Closed() {
				t.Fatal("replacement output was closed by the old notification")
			}
			currentOutputs[1].reader.(*SwitchingAudioSource).cond.L.Lock()
			current := currentOutputs[1].reader.(*SwitchingAudioSource).source[currentOutputs[1].reader.(*SwitchingAudioSource).which]
			currentOutputs[1].reader.(*SwitchingAudioSource).cond.L.Unlock()
			if current != newSource {
				t.Fatalf("replacement output reads %v, want %v", current, newSource)
			}
			if len(p.ev) != 0 {
				t.Fatalf("stale notification emitted events: %v", p.ev)
			}
			if got := p.StreamGen(); got != newGen {
				t.Fatalf("replacement generation changed to %d, want %d", got, newGen)
			}
		})
	}
}

func TestImmediateStreamEOFCarriesItsGeneration(t *testing.T) {
	p, outputs := newControllablePlayer(t, 0)
	source := rampSource(0, 0, 0)
	if err := p.SetPrimaryStream(source, false, false); err != nil {
		t.Fatal(err)
	}
	generation := p.StreamGen()
	if ev := <-p.Receive(); ev.Type != EventTypePlay || ev.StreamGen != generation {
		t.Fatalf("unexpected start event: %+v", ev)
	}
	out := outputs()[0]
	readResult := output.ReadSamples(out.reader, make([]float32, 64))
	if readResult.Err != io.EOF {
		t.Fatalf("EOF error = %v, want io.EOF", readResult.Err)
	}
	if readResult.Source != source || readResult.StreamGen != generation || readResult.CompletionID == 0 {
		t.Fatalf("EOF identity = (%v, %d, %d), want (%v, %d, nonzero)", readResult.Source, readResult.StreamGen, readResult.CompletionID, source, generation)
	}
	out.errCh <- output.TagOutputError(readResult, readResult.Err)

	deadline := time.After(time.Second)
	for {
		select {
		case ev := <-p.Receive():
			if ev.Type != EventTypeNotPlaying || ev.StreamGen != generation || ev.Source != source {
				t.Fatalf("unexpected terminal event: %+v", ev)
			}
			return
		case <-deadline:
			t.Fatal("timed out waiting for generation-tagged EOF")
		}
	}
}

func TestPromotedIncomingEOFIsEmittedOnceAcrossAcknowledgement(t *testing.T) {
	const fadeSamples = 400
	p, outputs := newControllablePlayer(t, fadeSamples)
	outgoing := constSource(2000, 0.5, 0)
	incoming := rampSource(0, 0, 0)
	if err := p.SetPrimaryStream(outgoing, false, false); err != nil {
		t.Fatal(err)
	}
	firstGeneration := p.StreamGen()
	<-p.Receive()
	p.SetSecondaryStream(incoming)
	reader := outputs()[0].reader.(*SwitchingAudioSource)
	readUntilFading(t, reader, 128)
	select {
	case ev := <-p.Receive():
		if ev.Type != EventTypeNotPlaying || ev.StreamGen != firstGeneration {
			t.Fatalf("outgoing completion = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("outgoing completion was not reported")
	}

	var incomingEOF output.ReadResult
	for i := 0; i < 1000; i++ {
		incomingEOF = output.ReadSamples(reader, make([]float32, 128))
		if incomingEOF.Err != nil {
			break
		}
	}
	if incomingEOF.Err != io.EOF || incomingEOF.Source != incoming || incomingEOF.StreamGen != firstGeneration+1 || incomingEOF.CompletionID == 0 {
		t.Fatalf("incoming EOF before acknowledgement = %+v", incomingEOF)
	}

	if err := p.SetPrimaryStream(incoming, false, false); err != nil {
		t.Fatal(err)
	}
	incomingGeneration := p.StreamGen()
	if ev := <-p.Receive(); ev.Type != EventTypePlay || ev.StreamGen != incomingGeneration {
		t.Fatalf("promotion acknowledgement = %+v", ev)
	}
	resumedEOF := output.ReadSamples(reader, make([]float32, 128))
	if resumedEOF.Err != io.EOF || resumedEOF.CompletionID != incomingEOF.CompletionID {
		t.Fatalf("resumed EOF = %+v, want same completion %d", resumedEOF, incomingEOF.CompletionID)
	}

	select {
	case ev := <-p.Receive():
		if ev.Type != EventTypeNotPlaying || ev.Source != incoming || ev.StreamGen != incomingGeneration {
			t.Fatalf("incoming completion = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("incoming completion was not reported")
	}
	select {
	case ev := <-p.Receive():
		t.Fatalf("duplicate completion emitted: %+v", ev)
	case <-time.After(25 * time.Millisecond):
	}
}

func TestCrossfadePromotionKeepsIncomingGeneration(t *testing.T) {
	const fadeSamples = 400
	p, outputs := newControllablePlayer(t, fadeSamples)
	a := constSource(2000, 0.5, 0)
	b := rampSource(1600, 100000, 0)
	if err := p.SetPrimaryStream(a, false, false); err != nil {
		t.Fatal(err)
	}
	firstGen := p.StreamGen()
	<-p.Receive()
	p.SetSecondaryStream(b)
	out := outputs()[0]
	readUntilFading(t, out.reader.(*SwitchingAudioSource), 128)
	select {
	case ev := <-p.Receive():
		if ev.Type != EventTypeNotPlaying || ev.StreamGen != firstGen || ev.Source != a {
			t.Fatalf("crossfade completion = %+v, want outgoing generation %d", ev, firstGen)
		}
	case <-time.After(time.Second):
		t.Fatal("crossfade promotion did not report the outgoing source")
	}

	if err := p.SetPrimaryStream(b, false, false); err != nil {
		t.Fatal(err)
	}
	secondGen := p.StreamGen()
	if secondGen != firstGen+1 {
		t.Fatalf("incoming generation = %d, want %d", secondGen, firstGen+1)
	}
	if ev := <-p.Receive(); ev.Type != EventTypePlay || ev.StreamGen != secondGen {
		t.Fatalf("incoming play event = %+v", ev)
	}
	reader := out.reader.(*SwitchingAudioSource)
	reader.cond.L.Lock()
	current := reader.source[reader.which]
	currentGeneration := reader.generation[reader.which]
	reader.cond.L.Unlock()
	if current != b || currentGeneration != secondGen {
		t.Fatalf("promoted source identity = (%v, %d), want (%v, %d)", current, currentGeneration, b, secondGen)
	}
}

func TestStreamGenSeparatesStaleAndIncomingNotPlayingAndStop(t *testing.T) {
	var (
		outMu   sync.Mutex
		outputs []*controllableOutput
	)
	p := &Player{
		log:     &librespot.NullLogger{},
		cmd:     make(chan playerCmd),
		ev:      make(chan Event, 128),
		done:    make(chan struct{}),
		closing: make(chan struct{}),
		newOutput: func(reader librespot.Float32Reader, _ float32) (output.Output, error) {
			out := &controllableOutput{
				closedCh: make(chan struct{}),
				errCh:    make(chan error, 1),
				reader:   reader,
			}
			outMu.Lock()
			outputs = append(outputs, out)
			outMu.Unlock()
			return out, nil
		},
	}
	go p.manageLoop()
	t.Cleanup(p.Close)

	latestOutput := func() *controllableOutput {
		outMu.Lock()
		defer outMu.Unlock()
		return outputs[len(outputs)-1]
	}

	// 1) Stale NotPlaying (gen 1) vs incoming NotPlaying (gen 2) buffered together.
	s1 := rampSource(16, 0, 0)
	if err := p.SetPrimaryStream(s1, false, false); err != nil {
		t.Fatalf("set s1 failed: %v", err)
	}
	gen1 := p.StreamGen()
	out1 := latestOutput()
	if err := readUntilDone(t, out1.reader); err == nil {
		t.Fatal("expected EOF reading s1")
	}
	out1.errCh <- nil
	waitOutputClosed(t, out1)
	// Barrier so manageLoop has finished emitting gen 1's event before s2 installs.
	_ = p.PositionMs()

	s2 := rampSource(16, 100, 0)
	if err := p.SetPrimaryStream(s2, false, false); err != nil {
		t.Fatalf("set s2 failed: %v", err)
	}
	gen2 := p.StreamGen()
	if gen2 <= gen1 {
		t.Fatalf("expected gen2 > gen1, got %d <= %d", gen2, gen1)
	}
	out2 := latestOutput()
	if err := readUntilDone(t, out2.reader); err == nil {
		t.Fatal("expected EOF reading s2")
	}
	out2.errCh <- nil
	waitOutputClosed(t, out2)
	_ = p.PositionMs()

	var staleNotPlaying, incomingNotPlaying int
	for len(p.ev) > 0 {
		ev := <-p.Receive()
		if ev.Type == EventTypeNotPlaying {
			if ev.StreamGen == gen1 {
				staleNotPlaying++
			} else if ev.StreamGen == gen2 {
				incomingNotPlaying++
			} else {
				t.Fatalf("unexpected NotPlaying StreamGen %d (want %d or %d)", ev.StreamGen, gen1, gen2)
			}
		}
	}
	if staleNotPlaying == 0 || incomingNotPlaying == 0 {
		t.Fatalf("expected both stale (gen %d: %d) and incoming (gen %d: %d) NotPlaying events", gen1, staleNotPlaying, gen2, incomingNotPlaying)
	}

	// 2) Stale Stop (gen 3) vs incoming Stop (gen 4) buffered together.
	s3 := rampSource(64, 0, 0)
	if err := p.SetPrimaryStream(s3, false, false); err != nil {
		t.Fatalf("set s3 failed: %v", err)
	}
	gen3 := p.StreamGen()
	err3 := errors.New("stale output failure")
	out3 := latestOutput()
	out3.errCh <- &SourceError{Source: s3, StreamGen: gen3, Err: err3}
	waitOutputClosed(t, out3)
	_ = p.PositionMs()

	s4 := rampSource(64, 100, 0)
	if err := p.SetPrimaryStream(s4, false, false); err != nil {
		t.Fatalf("set s4 failed: %v", err)
	}
	gen4 := p.StreamGen()
	err4 := errors.New("incoming output failure")
	out4 := latestOutput()
	out4.errCh <- &SourceError{Source: s4, StreamGen: gen4, Err: err4}
	waitOutputClosed(t, out4)
	_ = p.PositionMs()

	var sawStaleStop, sawIncomingStop bool
	for len(p.ev) > 0 {
		ev := <-p.Receive()
		if ev.Type == EventTypeStop {
			switch ev.StreamGen {
			case gen3:
				if ev.Source != librespot.AudioSource(s3) || !errors.Is(ev.Err, err3) {
					t.Fatalf("gen3 Stop mismatch: %+v", ev)
				}
				sawStaleStop = true
			case gen4:
				if ev.Source != librespot.AudioSource(s4) || !errors.Is(ev.Err, err4) {
					t.Fatalf("gen4 Stop mismatch: %+v", ev)
				}
				sawIncomingStop = true
			default:
				t.Fatalf("unexpected Stop StreamGen %d", ev.StreamGen)
			}
		}
	}
	if !sawStaleStop || !sawIncomingStop {
		t.Fatalf("sawStaleStop=%v sawIncomingStop=%v, want both true", sawStaleStop, sawIncomingStop)
	}

	// 3) Concurrent StreamGen reads while swapping primary streams under -race.
	stopReaders := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			var prev uint64
			for {
				select {
				case <-stopReaders:
					return
				default:
					cur := p.StreamGen()
					if cur < prev {
						t.Errorf("StreamGen went backwards: %d -> %d", prev, cur)
						return
					}
					prev = cur
				}
			}
		})
	}
	for range 16 {
		if err := p.SetPrimaryStream(rampSource(32, 0, 0), false, false); err != nil {
			t.Fatalf("concurrent SetPrimaryStream failed: %v", err)
		}
		for len(p.ev) > 0 {
			<-p.Receive()
		}
	}
	close(stopReaders)
	wg.Wait()
}
