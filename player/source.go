package player

import (
	"errors"
	"io"
	"math"
	"sync"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/output"
)

// maxSampleValue is the largest sample value that survives the int16 output
// conversion without overflowing (32767/32768). Mixed samples are clamped to
// [-1, maxSampleValue] so a crossfade can never wrap around to a click.
const maxSampleValue = float32(0x7fff) / float32(0x8000)

// lookaheadHeadroom is how many samples beyond the crossfade length are
// buffered. Serving playback only from this headroom keeps a full crossfade
// worth of audio in reserve, so the fade always has its complete length
// available when the end of a track is discovered.
const lookaheadHeadroom = 8 * 1024

// SourceError tags a read failure with the audio source and generation that produced it.
// The output loop reads the current source while the manage loop may replace
// it at any time, so by the time a failure is handled the slot can name a
// different (healthy) track: without the tag the embedder cannot tell a
// stale failure for a superseded track from a live one and reloads whatever
// happens to be current. Error() reports the inner message verbatim so log
// lines and errors.Is/As matching behave as before.
type SourceError struct {
	Source       librespot.AudioSource
	StreamGen    uint64
	CompletionID uint64
	Err          error
}

func (e *SourceError) Error() string { return e.Err.Error() }
func (e *SourceError) Unwrap() error { return e.Err }

func (e *SourceError) StreamIdentity() (librespot.AudioSource, uint64) {
	return e.Source, e.StreamGen
}

type SourceCompletion struct {
	Source    librespot.AudioSource
	StreamGen uint64
	ID        uint64
}

type SwitchingAudioSource struct {
	source map[bool]librespot.AudioSource
	which  bool
	cond   *sync.Cond

	done        chan struct{}
	completions chan struct{}
	pendingDone []SourceCompletion
	generation  map[bool]uint64
	completed   map[bool]SourceCompletion
	nextDoneID  uint64

	// Crossfade state. When crossfadeSamples is zero the source behaves
	// exactly as it did before crossfade support was introduced.
	//
	// While crossfading is enabled, audio is buffered ahead of playback in a
	// ring buffer (buf) holding up to crossfadeSamples plus a small headroom.
	// This lookahead is how the end of the primary source is discovered
	// before it is audible: when the decoder returns EOF, the ring holds the
	// track's tail. If a secondary source is available, the tail is faded out
	// while the secondary fades in with equal-power gains.
	crossfadeSamples int
	buf              []float32 // lookahead ring, len == crossfadeSamples+lookaheadHeadroom
	bufStart         int       // ring read index
	bufLen           int       // samples currently buffered
	primaryEOF       bool      // primary decoder returned EOF, ring holds its tail
	primaryEOFSource librespot.AudioSource
	primaryEOFGen    uint64
	pendingErr       error     // non-EOF read error, delivered once the ring drains
	fading           bool      // mixing ring tail (fade out) with primary slot (fade in)
	fadeTotal        int       // samples of tail at fade start, gain ramp length
	fadePos          int       // samples of tail already mixed
	scratch          []float32 // reusable buffer for fill and fade-in reads
}

// NewSwitchingAudioSource creates an audio source that switches seamlessly
// between a primary and a prefetched secondary source.
//
// If crossfadeSamples is greater than zero, track transitions overlap by up
// to that many samples (interleaved, so frames times channels) with an
// equal-power crossfade. A value of zero disables crossfading and preserves
// gapless behavior.
func NewSwitchingAudioSource(crossfadeSamples int) *SwitchingAudioSource {
	if crossfadeSamples < 0 {
		crossfadeSamples = 0
	}

	// Round down to a whole frame so channels never desynchronize.
	crossfadeSamples -= crossfadeSamples % Channels

	s := &SwitchingAudioSource{
		source:           map[bool]librespot.AudioSource{},
		cond:             sync.NewCond(&sync.Mutex{}),
		done:             make(chan struct{}, 1),
		completions:      make(chan struct{}, 1),
		generation:       make(map[bool]uint64),
		completed:        make(map[bool]SourceCompletion),
		crossfadeSamples: crossfadeSamples,
	}

	if crossfadeSamples > 0 {
		s.buf = make([]float32, crossfadeSamples+lookaheadHeadroom)
		s.scratch = make([]float32, 8*1024)
	}

	return s
}

func (s *SwitchingAudioSource) SetPrimary(source librespot.AudioSource) {
	s.cond.L.Lock()
	gen := s.generation[s.which]
	if source != s.source[s.which] {
		gen++
	}
	displaced := s.setPrimaryLocked(source, gen)
	s.cond.L.Unlock()
	if displaced != nil && displaced != source {
		closeDetached(displaced)
	}
}

func (s *SwitchingAudioSource) setPrimary(source librespot.AudioSource, generation uint64) {
	s.cond.L.Lock()
	displaced := s.setPrimaryLocked(source, generation)
	s.cond.L.Unlock()
	if displaced != nil && displaced != source {
		closeDetached(displaced)
	}
}

func (s *SwitchingAudioSource) setPrimaryLocked(source librespot.AudioSource, generation uint64) librespot.AudioSource {
	var displaced librespot.AudioSource
	sameIdentity := s.source[s.which] == source && s.generation[s.which] == generation
	// After a crossfade begins, the incoming source has already been promoted
	// to the primary slot. The embedder acknowledges the very same transition
	// by re-setting the source it was told is now playing: that must not
	// disturb the fade that is still in progress.
	if s.source[s.which] != source {
		// A genuinely new source replaces whatever was there, including any
		// in-flight crossfade tail and any unread EOF signal from the displaced source.
		s.resetCrossfade()
		displaced = s.source[s.which]
		s.source[s.which] = source
	}
	if !sameIdentity {
		s.resetCompletionLocked(s.which)
	}
	select {
	case <-s.done:
	default:
	}
	s.generation[s.which] = generation

	// If the same source was also prefetched into the secondary slot (e.g. a
	// manual skip straight to the prefetched track), drop the alias: switching
	// a source into itself would replay or fade into an exhausted stream.
	if s.source[!s.which] == source {
		delete(s.source, !s.which)
	}

	s.cond.Broadcast()
	return displaced
}

func (s *SwitchingAudioSource) SetSecondary(source librespot.AudioSource) {
	s.cond.L.Lock()
	old := s.source[!s.which]
	s.source[!s.which] = source
	s.resetCompletionLocked(!s.which)
	s.generation[!s.which] = s.generation[s.which] + 1
	s.cond.Broadcast()
	s.cond.L.Unlock()

	if old != nil && old != source {
		closeDetached(old)
	}
}

func (s *SwitchingAudioSource) resetCompletionLocked(slot bool) {
	previous := s.completed[slot]
	s.completed[slot] = SourceCompletion{}
	if previous.ID != 0 {
		pending := s.pendingDone[:0]
		for _, completion := range s.pendingDone {
			if completion.ID != previous.ID {
				pending = append(pending, completion)
			}
		}
		s.pendingDone = pending
	}
}

// closeDetached closes a displaced decoder off the caller's goroutine.
// Decoder Close waits on the decoder's own lock, which an in-flight Read
// holds across decode+network; closing inline would park manageLoop behind
// a stalled read. The decoder is already unlinked from the map, so no new
// read can start on it — an in-flight read either finishes first or fails
// with the decoder's closed error, which the read paths treat as
// displacement, never a use-after-free (both decoders reject post-close
// reads via a closed flag).
func closeDetached(source librespot.AudioSource) {
	go func() {
		_ = source.Close()
	}()
}

func (s *SwitchingAudioSource) Done() <-chan struct{} {
	return s.done
}

func (s *SwitchingAudioSource) Completions() <-chan struct{} {
	return s.completions
}

func (s *SwitchingAudioSource) TakeCompletions() []SourceCompletion {
	s.cond.L.Lock()
	completions := s.pendingDone
	s.pendingDone = nil
	s.cond.L.Unlock()
	return completions
}

func (s *SwitchingAudioSource) Read(p []float32) (n int, err error) {
	result := s.ReadWithOrigin(p)
	return result.N, result.Err
}

func (s *SwitchingAudioSource) ReadWithOrigin(p []float32) output.ReadResult {
	if s.crossfadeSamples > 0 {
		return s.readCrossfade(p)
	}
	return s.readDirect(p)
}

// readDirect is the original, crossfade-free read path.
func (s *SwitchingAudioSource) readDirect(p []float32) output.ReadResult {
	var source librespot.AudioSource
	var which bool
	var generation uint64
	var n int
	var err error
	for {
		s.cond.L.Lock()
		for s.source[s.which] == nil {
			s.cond.Wait()
		}
		source = s.source[s.which]
		which = s.which
		generation = s.generation[which]
		s.cond.L.Unlock()

		// Read without holding the lock: the decoder can block for a long
		// time on decode/network, and holding the lock here would serialize
		// SetPositionMs/PositionMs/Close behind an entire period read.
		n, err = source.Read(p)

		s.cond.L.Lock()
		if s.source[which] == source && s.generation[which] == generation {
			break
		}
		// The source was replaced or closed while reading.
		current := s.source[which]
		s.cond.L.Unlock()

		if err == nil || current == nil {
			// Unchanged behavior: stale samples, or the terminal error
			// after a stop/close that emptied the slot, go to the caller.
			return output.ReadResult{N: n, Err: err, Source: source, StreamGen: generation}
		}
		// A live replacement took over mid-read: the error is an artifact
		// of the switch (typically the displaced decoder was closed under
		// us), not a media failure. Re-read from the live source instead
		// of failing the output over the previous track's stream.
	}

	// Keep source validation and EOF slot mutation under the same lock.
	defer s.cond.L.Unlock()

	if errors.Is(err, io.EOF) {
		// notify this source is done. Non-blocking: if done already has
		// a pending value, manageLoop hasn't consumed it yet so another
		// EventTypeNotPlaying would be redundant.
		completion := s.reportDone(which, source, generation)

		// if there's no other source just let the EOF through
		if s.source[!which] == nil {
			return output.ReadResult{N: n, Err: io.EOF, Source: source, StreamGen: generation, CompletionID: completion.ID}
		}

		// delete current source and switch to the other one
		_ = source.Close()
		delete(s.source, which)
		s.which = !which

		// ignore the EOF, we have mode data
		return output.ReadResult{N: n, Source: source, StreamGen: generation}
	} else if err != nil {
		// The slot still names this source, so the failure is live:
		// tag it so the embedder can tell it apart from a stale
		// failure for a track that has since been replaced.
		return output.ReadResult{N: n, Err: &SourceError{Source: source, StreamGen: generation, Err: err}, Source: source, StreamGen: generation}
	}

	return output.ReadResult{N: n, Source: source, StreamGen: generation}
}

// readCrossfade is the read path used when crossfading is enabled. Playback
// is served from a lookahead ring buffer so the end of the current track is
// known before it is audible. While the track is still decoding, a full
// crossfade worth of samples is kept in reserve and playback is served only
// from the headroom above it, guaranteeing the complete fade length is
// available the moment EOF is discovered.
//
// Unlike the original upstream implementation, this fork releases the cond
// lock across every decoder read and re-validates the source identity after
// each read: the same reason readDirect does. Crossfade state is only
// touched while the lock is held; decoder output lands in scratch and is
// copied into the ring under the lock.
func (s *SwitchingAudioSource) readCrossfade(p []float32) output.ReadResult {
	for {
		s.cond.L.Lock()

		if s.fading {
			n, err := s.readFadeLocked(p)
			result := s.readResultLocked(n, err)
			s.cond.L.Unlock()
			return result
		}

		for s.source[s.which] == nil && !(s.primaryEOF && s.bufLen > 0) {
			s.cond.Wait()
		}

		// Refill the lookahead with bounded reads. Decoders greedily fill
		// whatever buffer they are handed, so reads are capped to keep each
		// one short; playback is served as soon as anything is buffered and
		// the ring keeps filling a little further on every call.
		budget := 2 * len(s.scratch)
		for !s.primaryEOF && s.pendingErr == nil && s.bufLen < len(s.buf) &&
			(s.bufLen == 0 || budget > 0) {
			src := s.source[s.which]
			if src == nil {
				break
			}
			which := s.which
			generation := s.generation[which]
			// Cap the read to the ring's free capacity so the copy below
			// never discards samples. Computed under the lock; bufLen only
			// shrinks while the lock is released.
			readCap := min(len(s.freeChunkLocked()), len(s.scratch))

			s.cond.L.Unlock()
			nn, rerr := src.Read(s.scratch[:readCap])
			s.cond.L.Lock()

			if s.source[which] != src || s.generation[which] != generation {
				// The source was replaced mid-read; discard the data and
				// re-evaluate the (possibly new) state on the next loop.
				continue
			}

			s.appendChunk(s.scratch[:nn])
			budget -= nn
			if errors.Is(rerr, io.EOF) {
				// Frame-align defensively so a torn final frame cannot
				// desynchronize channels during the fade.
				s.bufLen -= s.bufLen % Channels
				s.primaryEOF = true
				s.primaryEOFSource = src
				s.primaryEOFGen = generation
			} else if rerr != nil {
				// Deliver buffered audio first; the error surfaces once the
				// ring drains, mirroring how the original path returned data
				// alongside errors.
				s.pendingErr = &SourceError{Source: src, StreamGen: generation, Err: rerr}
			}
		}

		if !s.primaryEOF && s.pendingErr == nil {
			// While the track is still decoding, serve only the audio above
			// the crossfade reserve. If the ring has not built up that far
			// yet (right after a start or seek), serve from what exists so
			// playback is never stalled; a track that ends this early simply
			// gets a proportionally shorter fade.
			limit := s.bufLen - s.crossfadeSamples
			if limit <= 0 {
				limit = min(s.bufLen, len(p))
			}
			n := s.popChunk(p, limit)
			result := s.readResultLocked(n, nil)
			s.cond.L.Unlock()
			return result
		}

		if s.pendingErr != nil && !s.primaryEOF {
			if s.bufLen > 0 {
				n := s.popChunk(p, s.bufLen)
				result := s.readResultLocked(n, nil)
				s.cond.L.Unlock()
				return result
			}
			err := s.pendingErr
			s.pendingErr = nil
			result := s.readResultLocked(0, err)
			s.cond.L.Unlock()
			return result
		}

		if s.source[!s.which] != nil {
			// There is a next track. Any buffered audio beyond the fade
			// length plays out plainly first.
			if s.bufLen > s.crossfadeSamples {
				n := s.popChunk(p, s.bufLen-s.crossfadeSamples)
				result := s.readResultLocked(n, nil)
				s.cond.L.Unlock()
				return result
			}

			// Report the current track as done, close the outgoing decoder
			// (its remaining audio is already buffered) and promote the next
			// one to the primary slot. The buffered tail fades out over it
			// from the very next read.
			s.reportDone(s.which, s.primaryEOFSource, s.primaryEOFGen)
			outgoing := s.source[s.which]
			delete(s.source, s.which)
			s.which = !s.which
			s.fading = true
			s.fadeTotal = s.bufLen
			s.fadePos = 0
			s.cond.L.Unlock()

			if outgoing != nil {
				_ = outgoing.Close()
			}
			continue
		}

		if s.bufLen == 0 {
			// Tail fully drained and nobody to switch to: this is the end
			// of playback, matching the original EOF timing.
			eofSource := s.primaryEOFSource
			eofGen := s.primaryEOFGen
			if eofSource == nil {
				eofSource = s.source[s.which]
				eofGen = s.generation[s.which]
			}
			completion := s.reportDone(s.which, eofSource, eofGen)
			s.cond.L.Unlock()
			return output.ReadResult{Err: io.EOF, Source: completion.Source, StreamGen: completion.StreamGen, CompletionID: completion.ID}
		}

		// No next track (yet): keep draining the tail. A late prefetch can
		// still upgrade this to a crossfade on a following read.
		n := s.popChunk(p, s.bufLen)
		drained := s.bufLen == 0
		var completion SourceCompletion
		if drained {
			eofSource := s.primaryEOFSource
			eofGen := s.primaryEOFGen
			if eofSource == nil {
				eofSource = s.source[s.which]
				eofGen = s.generation[s.which]
			}
			completion = s.reportDone(s.which, eofSource, eofGen)
		}
		result := s.readResultLocked(n, nil)
		if drained {
			result.Err = io.EOF
			result.Source = completion.Source
			result.StreamGen = completion.StreamGen
			result.CompletionID = completion.ID
		}
		s.cond.L.Unlock()
		return result
	}
}

func (s *SwitchingAudioSource) readResultLocked(n int, err error) output.ReadResult {
	result := output.ReadResult{N: n, Err: err}
	if err != nil {
		var sourceErr *SourceError
		if errors.As(err, &sourceErr) {
			result.Source = sourceErr.Source
			result.StreamGen = sourceErr.StreamGen
			result.CompletionID = sourceErr.CompletionID
			return result
		}
	}
	if s.primaryEOF && !s.fading && s.primaryEOFSource != nil {
		result.Source = s.primaryEOFSource
		result.StreamGen = s.primaryEOFGen
	} else {
		result.Source = s.source[s.which]
		result.StreamGen = s.generation[s.which]
	}
	for slot := range s.completed {
		completion := s.completed[slot]
		if completion.Source == result.Source && completion.StreamGen == result.StreamGen {
			result.CompletionID = completion.ID
			break
		}
	}
	return result
}

// readFadeLocked mixes the buffered tail of the previous track (fading out)
// with the already-promoted primary source (fading in) using equal-power
// gains. The cond lock must be held; it is released across the fade-in
// decoder read and re-validated.
func (s *SwitchingAudioSource) readFadeLocked(p []float32) (n int, err error) {
	want := min(len(p), s.fadeTotal-s.fadePos, len(s.scratch))
	want -= want % Channels
	if want <= 0 {
		// Nothing left to mix (e.g. a zero-length tail).
		s.finishFade()
		return 0, nil
	}

	// Read the fade-in side without holding the lock. A short read simply
	// mixes a shorter chunk; EOF means the next track is shorter than the
	// fade, mix against silence and let the regular EOF handling deal with
	// it once the tail is done.
	var nIn int
	src := s.source[s.which]
	if src != nil {
		which := s.which
		generation := s.generation[which]
		s.cond.L.Unlock()
		var rerr error
		nIn, rerr = src.Read(s.scratch[:want])
		s.cond.L.Lock()

		nIn -= nIn % Channels
		if s.source[which] != src || s.generation[which] != generation || !s.fading {
			// The fade was reset while reading (manual skip). Discard the
			// data; the caller re-evaluates on the next read.
			return 0, nil
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return 0, &SourceError{Source: src, StreamGen: generation, Err: rerr}
		}
	}

	chunk := want
	if nIn > 0 {
		chunk = nIn
	}

	for i := 0; i < chunk; i += Channels {
		// One gain per frame, cheap equal-power curves.
		x := float64(s.fadePos+i) / float64(s.fadeTotal)
		gainOut := float32(math.Cos(x * math.Pi / 2))
		gainIn := float32(math.Sin(x * math.Pi / 2))

		for c := 0; c < Channels; c++ {
			sample := s.buf[(s.bufStart+i+c)%len(s.buf)] * gainOut
			if i+c < nIn {
				sample += s.scratch[i+c] * gainIn
			}

			// Clamp so the int16 output conversion cannot overflow.
			if sample > maxSampleValue {
				sample = maxSampleValue
			} else if sample < -1 {
				sample = -1
			}

			p[i+c] = sample
		}
	}

	s.bufStart = (s.bufStart + chunk) % len(s.buf)
	s.bufLen -= chunk
	s.fadePos += chunk

	if s.fadePos >= s.fadeTotal {
		s.finishFade()
	}

	return chunk, nil
}

// finishFade clears all crossfade state, returning to normal lookahead
// buffering of the (already promoted) primary source.
func (s *SwitchingAudioSource) finishFade() {
	s.fading = false
	s.fadeTotal = 0
	s.fadePos = 0
	s.bufStart = 0
	s.bufLen = 0
	s.primaryEOF = false
	s.primaryEOFSource = nil
	s.primaryEOFGen = 0
}

// resetCrossfade drops any lookahead and fade state, for when the current
// source is being replaced entirely (e.g. a manual skip).
func (s *SwitchingAudioSource) resetCrossfade() {
	if s.crossfadeSamples == 0 {
		return
	}

	s.pendingErr = nil
	s.finishFade()
}

// freeChunk returns the largest contiguous writable slice of the ring buffer.
// Only valid while the cond lock is held.
func (s *SwitchingAudioSource) freeChunkLocked() []float32 {
	start := (s.bufStart + s.bufLen) % len(s.buf)
	end := min(start+(len(s.buf)-s.bufLen), len(s.buf))
	return s.buf[start:end]
}

// appendChunk appends scratch into the lookahead ring; scratch capacity is
// capped to the free chunk size so the copy always fits.
func (s *SwitchingAudioSource) appendChunk(data []float32) {
	free := s.freeChunkLocked()
	free = free[:min(len(free), len(data))]
	copy(free, data[:len(free)])
	s.bufLen += len(free)
}

// popChunk copies up to limit buffered samples into p and consumes them from
// the ring. The amount served is frame-aligned so the ring can never end up
// on a torn frame.
func (s *SwitchingAudioSource) popChunk(p []float32, limit int) (n int) {
	want := min(len(p), limit, s.bufLen)
	want -= want % Channels

	for n < want {
		end := min(s.bufStart+(want-n), len(s.buf))
		nn := copy(p[n:want], s.buf[s.bufStart:end])
		s.bufStart = (s.bufStart + nn) % len(s.buf)
		s.bufLen -= nn
		n += nn
	}
	return n
}

func (s *SwitchingAudioSource) reportDone(slot bool, source librespot.AudioSource, generation uint64) SourceCompletion {
	if source == nil {
		return SourceCompletion{}
	}
	if previous := s.completed[slot]; previous.Source == source && previous.StreamGen == generation && previous.ID != 0 {
		return previous
	}
	s.nextDoneID++
	completion := SourceCompletion{Source: source, StreamGen: generation, ID: s.nextDoneID}
	s.completed[slot] = completion
	s.pendingDone = append(s.pendingDone, completion)
	select {
	case s.completions <- struct{}{}:
	default:
	}
	select {
	case s.done <- struct{}{}:
	default:
	}
	return completion
}

func (s *SwitchingAudioSource) SetPositionMs(pos int64) error {
	s.cond.L.Lock()
	defer s.cond.L.Unlock()

	if s.source[s.which] == nil {
		return nil
	}

	// Seeking invalidates both the lookahead and any fade in progress: the
	// remains of the previous track are dropped and buffering restarts at
	// the new position.
	s.resetCrossfade()

	if err := s.source[s.which].SetPositionMs(pos); err != nil {
		return err
	}

	s.resetCompletionLocked(s.which)
	select {
	case <-s.done:
	default:
	}
	return nil
}

func (s *SwitchingAudioSource) PositionMs() int64 {
	s.cond.L.Lock()
	defer s.cond.L.Unlock()

	if s.source[s.which] == nil {
		return 0
	}

	pos := s.source[s.which].PositionMs()
	if s.crossfadeSamples > 0 && !s.fading {
		// The decoder runs ahead of playback by the buffered lookahead,
		// report where the listener actually is. While fading, the primary
		// slot holds the incoming track which has no lookahead yet.
		pos -= int64(s.bufLen / Channels * 1000 / SampleRate)
		if pos < 0 {
			pos = 0
		}
	}

	return pos
}

func (s *SwitchingAudioSource) Close() error {
	s.cond.L.Lock()
	var err error
	for _, which := range []bool{true, false} {
		if s.source[which] != nil {
			err = errors.Join(err, s.source[which].Close())
		}
		delete(s.source, which)
	}
	s.resetCrossfade()
	s.cond.L.Unlock()
	return err
}
