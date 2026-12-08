package player

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	cryptorand "crypto/rand"
	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/audio"
	"github.com/elxgy/go-librespot/cache"
	"github.com/elxgy/go-librespot/flac"
	"github.com/elxgy/go-librespot/output"
	"github.com/elxgy/go-librespot/playplay"
	downloadpb "github.com/elxgy/go-librespot/proto/spotify/download"
	extmetadatapb "github.com/elxgy/go-librespot/proto/spotify/extendedmetadata"
	audiofilespb "github.com/elxgy/go-librespot/proto/spotify/extendedmetadata/audiofiles"
	metadatapb "github.com/elxgy/go-librespot/proto/spotify/metadata"
	streamingpb "github.com/elxgy/go-librespot/proto/spotify/streaming"
	"github.com/elxgy/go-librespot/spclient"
	"github.com/elxgy/go-librespot/vorbis"
)

const (
	SampleRate = 44100
	Channels   = 2
)

const MaxStateVolume = 65535

const CdnUrlQuarantineDuration = 15 * time.Minute

func ptr[T any](v T) *T {
	return &v
}

type Player struct {
	log librespot.Logger

	crossfadeSamples          int
	flacEnabled               bool
	normalisationEnabled      bool
	normalisationUseAlbumGain bool
	normalisationPregain      float32
	countryCode               atomic.Pointer[string]

	sp       *spclient.Spclient
	audioKey *audio.KeyProvider
	events   EventManager
	cache    *cache.Cache

	cdnQuarantine   map[string]time.Time
	cdnQuarantineMu sync.Mutex

	newOutput func(source librespot.Float32Reader, volume float32) (output.Output, error)

	cmd       chan playerCmd
	ev        chan Event
	done      chan struct{}
	closing   chan struct{}
	closeOnce sync.Once

	volumeSteps uint32

	startedPlaying time.Time

	// streamGen counts primary streams set; written only by manageLoop, read from anywhere.
	streamGen atomic.Uint64
}

type playerCmdType int

const (
	playerCmdSet playerCmdType = iota
	playerCmdPlay
	playerCmdPause
	playerCmdStop
	playerCmdSeek
	playerCmdPosition
	playerCmdVolume
	playerCmdClose
)

type playerCmd struct {
	typ  playerCmdType
	data any
	resp chan any
}

type playerCmdDataSet struct {
	source  librespot.AudioSource
	primary bool
	paused  bool
	drop    bool
}

type Options struct {
	Spclient *spclient.Spclient
	AudioKey *audio.KeyProvider
	Events   EventManager

	Log librespot.Logger

	// Cache, when non-nil, is used to store and retrieve encrypted audio files
	// on disk, avoiding a CDN download when a track is played again.
	Cache *cache.Cache

	// FlacEnabled specifies if FLAC files should be preferred when available.
	// When setting this to true, it is assumed that the PlayPlay plugin is provided.
	FlacEnabled bool

	// CrossfadeSamples specifies how many interleaved samples tracks should
	// overlap during a track change (frames * Channels). Zero disables
	// crossfading and preserves gapless behavior.
	CrossfadeSamples int

	// NormalisationEnabled specifies if the volume should be normalised according
	// to Spotify parameters. Only track normalization is supported.
	NormalisationEnabled bool
	// NormalisationUseAlbumGain specifies whether album gain instead of track gain
	// should be used for normalisation
	NormalisationUseAlbumGain bool
	// NormalisationPregain specifies the pre-gain to apply when normalising the volume
	// in dB. Use negative values to avoid clipping.
	NormalisationPregain float32

	// CountryCode specifies the country code to use for media restrictions.
	CountryCode *string

	// AudioBackend specifies the audio backend to use (alsa, pulseaudio, etc).
	AudioBackend string
	// AudioDevice specifies the audio device name.
	//
	// This feature is support only for the alsa backend.
	AudioDevice string
	// MixerDevice specifies the audio mixer name.
	//
	// This feature is support only for the alsa backend.
	MixerDevice string
	// MixerControlName specifies the mixer control name.
	//
	// This only works in combination with Mixer.
	MixerControlName string

	// AudioBufferTime is the buffer time in microseconds.
	//
	// This is only supported on the alsa backend.
	AudioBufferTime int
	// AudioPeriodCount is the number of periods to request.
	//
	// This is only supported on the alsa backend.
	AudioPeriodCount int

	// ExternalVolume specifies, if the volume is controlled outside the app.
	//
	// This is only supported on the alsa and pipe backends.
	// The PulseAudio backend always uses external volume.
	ExternalVolume bool

	// VolumeUpdate is a channel on which volume updates will be sent back to
	// Spotify. This must be a buffered channel.
	VolumeUpdate chan float32

	// AudioOutputPipe is the path to the output pipe.
	//
	// This is only supported on the pipe backend.
	AudioOutputPipe string

	// AudioOutputPipeFormat is the format of the output pipe.
	// Available formats are: "s16le", "s32le", "f32le". Default is "s16le".
	//
	// This is only supported on the pipe backend.
	AudioOutputPipeFormat string

	// NewOutput, when non-nil, overrides default audio output creation.
	NewOutput func(source librespot.Float32Reader, volume float32) (output.Output, error)
}

func NewPlayer(opts *Options) (*Player, error) {
	newOut := opts.NewOutput
	if newOut == nil {
		newOut = func(reader librespot.Float32Reader, volume float32) (output.Output, error) {
			return output.NewOutput(&output.NewOutputOptions{
				Log:              opts.Log,
				Backend:          opts.AudioBackend,
				Reader:           reader,
				SampleRate:       SampleRate,
				ChannelCount:     Channels,
				Device:           opts.AudioDevice,
				Mixer:            opts.MixerDevice,
				Control:          opts.MixerControlName,
				InitialVolume:    volume,
				BufferTimeMicro:  opts.AudioBufferTime,
				PeriodCount:      opts.AudioPeriodCount,
				ExternalVolume:   opts.ExternalVolume,
				VolumeUpdate:     opts.VolumeUpdate,
				OutputPipe:       opts.AudioOutputPipe,
				OutputPipeFormat: opts.AudioOutputPipeFormat,
			})
		}
	}
	p := &Player{
		log:                       opts.Log,
		crossfadeSamples:          max(opts.CrossfadeSamples, 0),
		sp:                        opts.Spclient,
		audioKey:                  opts.AudioKey,
		events:                    opts.Events,
		cache:                     opts.Cache,
		cdnQuarantine:             make(map[string]time.Time),
		flacEnabled:               opts.FlacEnabled,
		normalisationEnabled:      opts.NormalisationEnabled,
		normalisationUseAlbumGain: opts.NormalisationUseAlbumGain,
		normalisationPregain:      opts.NormalisationPregain,
		newOutput:                 newOut,

		cmd:     make(chan playerCmd),
		ev:      make(chan Event, 128),
		done:    make(chan struct{}),
		closing: make(chan struct{}),
	}
	if opts.CountryCode != nil {
		cc := *opts.CountryCode
		p.countryCode.Store(&cc)
	}

	go p.manageLoop()

	return p, nil
}

var ErrPlayerClosed = errors.New("player: already closed")

func (p *Player) SetCountryCode(code string) {
	p.countryCode.Store(&code)
}

func (p *Player) sendCmd(cmd playerCmd) bool {
	select {
	case <-p.done:
		return false
	case p.cmd <- cmd:
		return true
	}
}

func (p *Player) emit(event Event) {
	select {
	case p.ev <- event:
	case <-p.closing:
	}
}

func (p *Player) manageLoop() {
	// currently available output device
	var out output.Output
	outErr := make(<-chan error)

	// initial volume is 1
	volume := float32(1)

	// whether the output is paused, so seek knows whether to resume after Drop
	paused := false

	// init main source
	source := NewSwitchingAudioSource(p.crossfadeSamples)
	pendingDone := make(map[uint64][]SourceCompletion)
	pendingErrors := make(map[uint64]Event)
	seenCompletions := make(map[uint64]uint64)

	emitCompletion := func(completion SourceCompletion) {
		if completion.ID == 0 {
			return
		}
		current := p.streamGen.Load()
		if completion.StreamGen > current {
			pendingDone[completion.StreamGen] = append(pendingDone[completion.StreamGen], completion)
			return
		}
		if completion.StreamGen < current {
			return
		}
		if seenCompletions[completion.StreamGen] == completion.ID {
			return
		}
		seenCompletions[completion.StreamGen] = completion.ID
		p.emit(Event{Type: EventTypeNotPlaying, StreamGen: completion.StreamGen, Source: completion.Source})
	}

	flushPending := func(generation uint64) {
		for seenGeneration := range seenCompletions {
			if seenGeneration < generation {
				delete(seenCompletions, seenGeneration)
			}
		}
		for gen, completions := range pendingDone {
			if gen <= generation {
				delete(pendingDone, gen)
				if gen == generation {
					for _, completion := range completions {
						emitCompletion(completion)
					}
				}
			}
		}
		if event, ok := pendingErrors[generation]; ok {
			delete(pendingErrors, generation)
			p.emit(event)
		}
		for gen := range pendingErrors {
			if gen < generation {
				delete(pendingErrors, gen)
			}
		}
	}

	retireOutput := func() {
		if out != nil {
			_ = out.Close()
			out = nil
			outErr = make(<-chan error)
		}
	}

	restartOutput := func() error {
		if out != nil {
			return nil
		}
		var err error
		out, err = p.newOutput(source, volume)
		if err != nil {
			return err
		}
		outErr = out.Error()
		if paused {
			return out.Pause()
		}
		return out.Resume()
	}

loop:
	for {
		select {
		case cmd := <-p.cmd:
			switch cmd.typ {
			case playerCmdSet:
				data := cmd.data.(playerCmdDataSet)
				if !data.primary {
					source.SetSecondary(data.source)
					cmd.resp <- nil
					break
				}

				// A closed output cannot be reused; replace it after the source
				// switch so the new device cannot consume the displaced source.
				if out != nil && out.Closed() {
					retireOutput()
				}

				// Flush the previous source BEFORE switching, otherwise the
				// new track's opening is buffered then dropped, clipping it
				// on pulseaudio (#292). Drop no longer restarts the stream.
				if data.drop && out != nil {
					_ = out.Drop()
				}

				// Count before installing the source so events and StreamGen()
				// reflect the new generation as soon as the output can read it.
				generation := p.streamGen.Add(1)

				// set source
				source.setPrimary(data.source, generation)
				if out == nil {
					var err error
					out, err = p.newOutput(source, volume)
					if err != nil {
						cmd.resp <- err
						break
					}
					outErr = out.Error()
					p.log.Debugf("created new output device")
				}
				if data.paused {
					if err := out.Pause(); err != nil {
						cmd.resp <- err
						break
					}
				} else {
					if err := out.Resume(); err != nil {
						cmd.resp <- err
						break
					}
				}
				paused = data.paused

				p.startedPlaying = time.Now()
				cmd.resp <- nil

				if data.paused {
					p.emit(Event{Type: EventTypePause, StreamGen: p.streamGen.Load()})
				} else {
					p.emit(Event{Type: EventTypePlay, StreamGen: p.streamGen.Load()})
				}
				flushPending(generation)
			case playerCmdPlay:
				if out != nil {
					if err := out.Resume(); err != nil {
						cmd.resp <- err
					} else {
						paused = false
						cmd.resp <- nil
						p.emit(Event{Type: EventTypeResume, StreamGen: p.streamGen.Load()})
					}
				} else {
					cmd.resp <- nil
				}
			case playerCmdPause:
				if out != nil {
					if err := out.Pause(); err != nil {
						cmd.resp <- err
					} else {
						paused = true
						cmd.resp <- nil
						p.emit(Event{Type: EventTypePause, StreamGen: p.streamGen.Load()})
					}
				} else {
					cmd.resp <- nil
				}
			case playerCmdStop:
				if out != nil {
					_ = out.Close()
					out = nil
					outErr = make(<-chan error)

					p.log.Tracef("closed output device because of stop command")
				}

				cmd.resp <- struct{}{}
				p.emit(Event{Type: EventTypeStop, StreamGen: p.streamGen.Load()})
			case playerCmdSeek:
				if out != nil {
					if err := source.SetPositionMs(cmd.data.(int64)); err != nil {
						cmd.resp <- err
					} else if err = out.Drop(); err != nil {
						cmd.resp <- err
					} else {
						// Drop no longer restarts the stream; resume unless paused.
						if !paused {
							err = out.Resume()
						}
						cmd.resp <- err
					}
				} else {
					cmd.resp <- nil
				}
			case playerCmdPosition:
				pos := source.PositionMs()
				if out != nil {
					delay, err := out.DelayMs()
					if err != nil {
						p.log.WithError(err).Warnf("failed getting output device delay")
						delay = 0
					}

					cmd.resp <- pos - delay
				} else {
					cmd.resp <- pos
				}
			case playerCmdVolume:
				volume = cmd.data.(float32)
				if out != nil {
					out.SetVolume(volume)
				}
			case playerCmdClose:
				break loop
			default:
				p.log.Warnf("unknown player command type: %d", cmd.typ)
			}
		case err := <-outErr:
			if err != nil {
				p.log.WithError(err).Errorf("output device failed")
			}
			if err == nil {
				// Legacy outputs use nil for drained EOF. The source completion
				// carries the identity; replace the dead device and let that event
				// drive the next-track transition.
				retireOutput()
				if restartErr := restartOutput(); restartErr != nil {
					p.emit(Event{Type: EventTypeStop, StreamGen: p.streamGen.Load(), Err: restartErr})
				}
				continue
			}

			var identity output.StreamIdentity
			if !errors.As(err, &identity) {
				// An untagged output failure belongs to the current device state.
				// Keep its legacy stop behavior, but retire the device first.
				retireOutput()
				p.emit(Event{Type: EventTypeStop, StreamGen: p.streamGen.Load(), Err: err})
				continue
			}
			failedSource, generation := identity.StreamIdentity()
			currentGeneration := p.streamGen.Load()
			var sourceErr *SourceError
			var completionID uint64
			if errors.As(err, &sourceErr) {
				completionID = sourceErr.CompletionID
			}
			var outputErr *output.OutputError
			if errors.As(err, &outputErr) && outputErr.CompletionID != 0 {
				completionID = outputErr.CompletionID
			}
			if generation != currentGeneration {
				if generation > currentGeneration {
					if completionID != 0 && errors.Is(err, io.EOF) {
						emitCompletion(SourceCompletion{Source: failedSource, StreamGen: generation, ID: completionID})
					} else {
						pendingErrors[generation] = Event{Type: EventTypeStop, StreamGen: generation, Source: failedSource, Err: err}
					}
				}
				retireOutput()
				if generation < currentGeneration {
					if restartErr := restartOutput(); restartErr != nil {
						p.emit(Event{Type: EventTypeStop, StreamGen: currentGeneration, Err: restartErr})
					}
				}
				continue
			}

			retireOutput()
			if completionID != 0 && errors.Is(err, io.EOF) {
				emitCompletion(SourceCompletion{Source: failedSource, StreamGen: generation, ID: completionID})
				continue
			}
			event := Event{Type: EventTypeStop, StreamGen: generation, Source: failedSource, Err: err}
			p.emit(event)
		case <-source.Completions():
			for _, completion := range source.TakeCompletions() {
				emitCompletion(completion)
			}
		}

	}

	// Stop the output device first so the output goroutine stops reading
	// from the source, then close the source (which closes the decoders).
	if out != nil {
		_ = out.Close()
		out = nil
	}

	_ = source.Close()

	close(p.done)
}

func (p *Player) HasBeenPlayingFor() time.Duration {
	if p.startedPlaying.IsZero() {
		return 0
	}

	return time.Since(p.startedPlaying)
}

// StreamGen identifies the primary stream currently set, counting up each time
// one is set. Read it after SetPrimaryStream to learn the generation of the
// stream just handed over; events carry the same value.
func (p *Player) StreamGen() uint64 {
	return p.streamGen.Load()
}

func (p *Player) Receive() <-chan Event {
	return p.ev
}

func (p *Player) Close() {
	p.closeOnce.Do(func() {
		close(p.closing)
		p.sendCmd(playerCmd{typ: playerCmdClose})
	})
	<-p.done
}

func (p *Player) SetVolume(val uint32) {
	vol := float32(val) / MaxStateVolume
	p.sendCmd(playerCmd{typ: playerCmdVolume, data: vol})
}

func (p *Player) Play() error {
	resp := make(chan any, 1)
	if !p.sendCmd(playerCmd{typ: playerCmdPlay, resp: resp}) {
		return ErrPlayerClosed
	}
	if err := <-resp; err != nil {
		return err.(error)
	}

	return nil
}

func (p *Player) Pause() error {
	resp := make(chan any, 1)
	if !p.sendCmd(playerCmd{typ: playerCmdPause, resp: resp}) {
		return ErrPlayerClosed
	}
	if err := <-resp; err != nil {
		return err.(error)
	}

	return nil
}

func (p *Player) Stop() {
	resp := make(chan any, 1)
	if !p.sendCmd(playerCmd{typ: playerCmdStop, resp: resp}) {
		return
	}
	<-resp
}

func (p *Player) SeekMs(pos int64) error {
	resp := make(chan any, 1)
	if !p.sendCmd(playerCmd{typ: playerCmdSeek, data: pos, resp: resp}) {
		return ErrPlayerClosed
	}
	if err := <-resp; err != nil {
		return err.(error)
	}

	return nil
}

func (p *Player) PositionMs() int64 {
	resp := make(chan any, 1)
	if !p.sendCmd(playerCmd{typ: playerCmdPosition, resp: resp}) {
		return 0
	}
	pos := <-resp
	return pos.(int64)
}

func (p *Player) SetPrimaryStream(source librespot.AudioSource, paused, drop bool) error {
	resp := make(chan any, 1)
	if !p.sendCmd(playerCmd{typ: playerCmdSet, data: playerCmdDataSet{source: source, primary: true, paused: paused, drop: drop}, resp: resp}) {
		return ErrPlayerClosed
	}
	if err := <-resp; err != nil {
		return err.(error)
	}

	return nil
}

func (p *Player) SetSecondaryStream(source librespot.AudioSource) {
	resp := make(chan any, 1)
	if !p.sendCmd(playerCmd{typ: playerCmdSet, data: playerCmdDataSet{source: source, primary: false}, resp: resp}) {
		return
	}
	<-resp
}

func (p *Player) httpChunkedReaderFromStorageResolve(ctx context.Context, log librespot.Logger, client *http.Client, storageResolve *downloadpb.StorageResolveResponse) (*audio.HttpChunkedReader, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if storageResolve.Result == downloadpb.StorageResolveResponse_STORAGE {
		return nil, fmt.Errorf("old storage not supported")
	} else if storageResolve.Result == downloadpb.StorageResolveResponse_RESTRICTED {
		return nil, librespot.ErrMediaRestricted
	} else if storageResolve.Result == downloadpb.StorageResolveResponse_CDN {
		if len(storageResolve.Cdnurl) == 0 {
			return nil, fmt.Errorf("no cdn urls")
		}

		log.Tracef("found %d cdn urls", len(storageResolve.Cdnurl))

		var err error
		for i := 0; i < len(storageResolve.Cdnurl); i++ {
			var cdnUrl *url.URL
			cdnUrl, err = url.Parse(storageResolve.Cdnurl[i])
			if err != nil {
				log.WithError(err).WithField("url", storageResolve.Cdnurl[i]).Warnf("failed parsing cdn url, trying next url")
				continue
			}

			if lastFailed, found := func() (time.Time, bool) {
				p.cdnQuarantineMu.Lock()
				defer p.cdnQuarantineMu.Unlock()
				t, ok := p.cdnQuarantine[cdnUrl.Host]
				return t, ok
			}(); found {
				if i == len(storageResolve.Cdnurl)-1 {
					log.WithField("host", cdnUrl.Host).Warnf("cannot skip cdn url because it is the last one")
				} else if time.Since(lastFailed) < CdnUrlQuarantineDuration {
					log.WithField("host", cdnUrl.Host).Infof("skipping cdn url because it has failed recently")
					continue
				}
			}

			var rawStream *audio.HttpChunkedReader
			rawStream, err = audio.NewHttpChunkedReaderContext(ctx, log, client, cdnUrl.String())
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				log.WithError(err).WithField("host", cdnUrl.Host).Warnf("failed creating chunked reader, trying next url")
				p.cdnQuarantineMu.Lock()
				p.cdnQuarantine[cdnUrl.Host] = time.Now()
				p.cdnQuarantineMu.Unlock()
				continue
			}

			p.cdnQuarantineMu.Lock()
			delete(p.cdnQuarantine, cdnUrl.Host)
			p.cdnQuarantineMu.Unlock()
			return rawStream, nil
		}

		return nil, fmt.Errorf("failed creating chunked reader for any cdn url: %w", err)
	} else {
		return nil, fmt.Errorf("unknown storage resolve result: %s", storageResolve.Result)
	}
}

func (p *Player) retrieveAudioKey(ctx context.Context, spotId librespot.SpotifyId, fileId []byte) ([]byte, error) {
	if playplay.Plugin.IsSupported() {
		resp, err := p.sp.PlayPlayRequest(ctx, fileId, &streamingpb.PlayPlayLicenseRequest{
			Version:       ptr(playplay.Plugin.GetVersion()),
			Token:         playplay.Plugin.GetToken(),
			ContentType:   ptr(streamingpb.ContentType_AUDIO_TRACK),
			Interactivity: ptr(streamingpb.Interactivity_INTERACTIVE),
			Timestamp:     ptr(time.Now().Unix()),
		})
		if err != nil {
			return nil, fmt.Errorf("failed requesting playplay license: %w", err)
		}

		key, err := playplay.Plugin.Deobfuscate(resp.ObfuscatedKey, fileId)
		if err != nil {
			return nil, fmt.Errorf("failed deobfuscating playplay key: %w", err)
		}

		return key, nil
	}

	return p.audioKey.Request(ctx, spotId.Id(), fileId)
}

// Spotify normalizes to -14 dB LUFS according to ITU-R BS.1770 standard
// See https://support.spotify.com/us/artists/article/loudness-normalization/
const spotifyLoudnessTarget = -14.0

func calculateNormalisationFactor(params *audiofilespb.NormalizationParams, pregain float32) float32 {
	if params == nil {
		return 1
	}
	// LoudnessDb is the integrated loudness of the track in LUFS (ITU-R BS.1770)
	// To normalize, calculate the gain needed to reach Spotify's target of -14 LUFS
	gainDb := spotifyLoudnessTarget - params.LoudnessDb + pregain

	// Convert gain from dB to linear scale
	normalisationFactor := float32(math.Pow(10, float64(gainDb/20)))

	// TruePeakDb from audio files response is in dBTP (dB True Peak)
	truePeakLinear := float32(math.Pow(10, float64(params.TruePeakDb)/20))
	if truePeakLinear <= 0 {
		return normalisationFactor
	}

	// Clamp to avoid exceeding full-scale (0 dBFS) after normalization
	// If the normalized peak would exceed 1.0, reduce the gain
	if normalisationFactor*truePeakLinear > 1 {
		normalisationFactor = 1 / truePeakLinear
	}
	return normalisationFactor
}

func (p *Player) getUnrestrictedTrack(ctx context.Context, spotId librespot.SpotifyId) (*metadatapb.Track, *audiofilespb.AudioFilesExtensionResponse, error) {
	req := &extmetadatapb.BatchedEntityRequest{
		EntityRequest: []*extmetadatapb.EntityRequest{{
			EntityUri: spotId.Uri(),
			Query: []*extmetadatapb.ExtensionQuery{
				{ExtensionKind: extmetadatapb.ExtensionKind_TRACK_V4},
				{ExtensionKind: extmetadatapb.ExtensionKind_AUDIO_FILES},
			},
		}},
	}
	resp, err := p.sp.ExtendedMetadata(ctx, req)
	if err != nil {
		return nil, nil, fmt.Errorf("failed getting track metadata: %w", err)
	}

	var trackMeta metadatapb.Track
	var audioFilesResp audiofilespb.AudioFilesExtensionResponse
	trackMetaFound := false
	for _, item := range resp.ExtendedMetadata {
		for _, extData := range item.ExtensionData {
			if extData.EntityUri != spotId.Uri() {
				continue
			}
			switch item.ExtensionKind {
			case extmetadatapb.ExtensionKind_TRACK_V4:
				if extData.Header.StatusCode != 200 {
					return nil, nil, fmt.Errorf("track metadata returned status %d", extData.Header.StatusCode)
				}
				if err := extData.ExtensionData.UnmarshalTo(&trackMeta); err != nil {
					return nil, nil, fmt.Errorf("failed unmarshalling track metadata: %w", err)
				}
				trackMetaFound = true
			case extmetadatapb.ExtensionKind_AUDIO_FILES:
				if extData.Header.StatusCode != 200 {
					break
				}
				if err := extData.ExtensionData.UnmarshalTo(&audioFilesResp); err != nil {
					return nil, nil, fmt.Errorf("failed unmarshalling audio files metadata: %w", err)
				}
			}
		}
	}

	if !trackMetaFound || len(trackMeta.Gid) == 0 {
		return nil, nil, fmt.Errorf("track metadata not found for %s", spotId.Uri())
	}

	media := librespot.NewMediaFromTrack(&trackMeta)
	if !isMediaRestricted(media, *p.countryCode.Load()) {
		return &trackMeta, &audioFilesResp, nil
	}

	for _, alt := range trackMeta.Alternative {
		media = librespot.NewMediaFromTrack(alt)
		if !isMediaRestricted(media, *p.countryCode.Load()) {
			trackMeta.Alternative = nil
			trackMeta.Gid = alt.Gid
			trackMeta.File = alt.File
			trackMeta.Preview = alt.Preview
			trackMeta.OriginalAudio = alt.OriginalAudio

			audioFilesResp.Files = nil
			audioFilesResp.DefaultFileNormalizationParams = nil
			audioFilesResp.DefaultAlbumNormalizationParams = nil
			for _, f := range alt.File {
				audioFilesResp.Files = append(audioFilesResp.Files, &audiofilespb.ExtendedAudioFile{File: f})
			}

			return &trackMeta, &audioFilesResp, nil
		}
	}

	return nil, nil, librespot.ErrMediaRestricted
}

// StartPosition is where media of the given duration should start playing when
// asked to start at position. A position past the end, which a transfer from a
// client with stale playback state can carry, would end the track the moment it
// started and skip straight to the next one, so the track starts over instead.
func StartPosition(position, duration int64) int64 {
	if position <= 0 || position >= duration {
		return 0
	}
	return position
}

func (p *Player) NewStream(ctx context.Context, client *http.Client, spotId librespot.SpotifyId, bitrate int, mediaPosition int64) (*Stream, error) {
	log := p.log.WithField("uri", spotId.Uri())

	// Remember the id the caller asked for: spotId is reassigned below when a
	// restricted track is relinked to an alternative.
	requestedId := spotId

	playbackId := make([]byte, 16)
	_, _ = cryptorand.Read(playbackId)

	p.events.PreStreamLoadNew(playbackId, spotId, mediaPosition)

	var normalisationFactor float32
	var media *librespot.Media
	var file *metadatapb.AudioFile
	if spotId.Type() == librespot.SpotifyIdTypeTrack {
		trackMeta, audioFilesResp, err := p.getUnrestrictedTrack(ctx, spotId)
		if err != nil {
			return nil, err
		}

		media = librespot.NewMediaFromTrack(trackMeta)
		spotId = media.Id()

		audioFiles := trackMeta.File
		if len(audioFiles) == 0 {
			for _, f := range audioFilesResp.Files {
				audioFiles = append(audioFiles, f.File)
			}
		}

		file = selectBestMediaFormat(audioFiles, bitrate, p.flacEnabled)
		if file == nil {
			return nil, librespot.ErrNoSupportedFormats
		}

		if p.normalisationEnabled {
			if p.normalisationUseAlbumGain {
				normalisationFactor = calculateNormalisationFactor(
					audioFilesResp.DefaultAlbumNormalizationParams,
					p.normalisationPregain,
				)
			} else {
				normalisationFactor = calculateNormalisationFactor(
					audioFilesResp.DefaultFileNormalizationParams,
					p.normalisationPregain,
				)
			}
		} else {
			normalisationFactor = 1
		}
	} else if spotId.Type() == librespot.SpotifyIdTypeEpisode {
		var episodeMeta metadatapb.Episode
		err := p.sp.ExtendedMetadataSimple(ctx, spotId, extmetadatapb.ExtensionKind_EPISODE_V4, &episodeMeta)
		if err != nil {
			return nil, fmt.Errorf("failed getting episode metadata: %w", err)
		}

		media = librespot.NewMediaFromEpisode(&episodeMeta)
		if isMediaRestricted(media, *p.countryCode.Load()) {
			return nil, librespot.ErrMediaRestricted
		}

		file = selectBestMediaFormat(episodeMeta.Audio, bitrate, p.flacEnabled)
		if file == nil {
			return nil, librespot.ErrNoSupportedFormats
		}

		normalisationFactor = 1
	} else {
		return nil, fmt.Errorf("unsupported spotify type: %s", spotId.Type())
	}

	p.events.PostStreamResolveAudioFile(playbackId, int32(bitrate), media, file)

	log.Debugf("selected format %s (%x)", file.Format.String(), file.FileId)

	// Prefer a cached copy of the encrypted audio file when available: this
	// avoids resolving storage and downloading from the CDN entirely. The audio
	// key is still required to decrypt it below.
	var rawStream interface {
		librespot.SizedReadAtSeeker
		io.Closer
	}

	// Close the raw stream if stream setup fails before it is handed off to a
	// Stream (e.g. a cached file that fails to decode); this releases the open
	// file handle or cancels the in-flight download.
	streamHandedOff := false
	defer func() {
		if !streamHandedOff && rawStream != nil {
			_ = rawStream.Close()
		}
	}()

	var audioKey []byte

	var cached interface {
		librespot.SizedReadAtSeeker
		io.Closer
	}
	if p.cache != nil {
		if c, ok := p.cache.File(file.FileId); ok {
			log.Debugf("using cached audio file (%d bytes)", c.Size())
			cached, _ = c.(interface {
				librespot.SizedReadAtSeeker
				io.Closer
			})
		}
	}

	if cached != nil {
		p.events.PostStreamRequestAudioKey(playbackId)

		var audioKeyErr error
		audioKey, audioKeyErr = p.retrieveAudioKey(ctx, spotId, file.FileId)
		if audioKeyErr != nil {
			var keyErr *audio.KeyProviderError
			if errors.As(audioKeyErr, &keyErr) {
				return nil, fmt.Errorf("failed retrieving audio key: %w: %w", librespot.ErrMediaRestricted, audioKeyErr)
			}
			return nil, fmt.Errorf("failed retrieving audio key: %w", audioKeyErr)
		}
		rawStream = cached
	} else {
		var storageResolve *downloadpb.StorageResolveResponse
		var audioKeyErrParallel, storageErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			audioKey, audioKeyErrParallel = p.retrieveAudioKey(ctx, spotId, file.FileId)
		}()
		go func() {
			defer wg.Done()
			storageResolve, storageErr = p.sp.ResolveStorageInteractive(ctx, file.FileId, file.Format, false)
		}()
		wg.Wait()
		if audioKeyErrParallel != nil {
			var keyErr *audio.KeyProviderError
			if errors.As(audioKeyErrParallel, &keyErr) {
				return nil, fmt.Errorf("failed retrieving audio key: %w: %w", librespot.ErrMediaRestricted, audioKeyErrParallel)
			}
			return nil, fmt.Errorf("failed retrieving audio key: %w", audioKeyErrParallel)
		}
		if storageErr != nil {
			return nil, fmt.Errorf("failed resolving track storage: %w", storageErr)
		}

		p.events.PostStreamRequestAudioKey(playbackId)
		p.events.PostStreamResolveStorage(playbackId)

		httpStream, err := p.httpChunkedReaderFromStorageResolve(ctx, log, client, storageResolve)
		if err != nil {
			return nil, fmt.Errorf("failed creating chunked reader: %w", err)
		}

		// Persist the encrypted file to the cache once it has been fully
		// downloaded. This is best-effort: caching failures never affect
		// playback.
		if p.cache != nil {
			fileId := file.FileId
			httpStream.OnComplete(func(r io.ReaderAt, size int64) {
				if err := p.cache.SaveFile(fileId, io.NewSectionReader(r, 0, size)); err != nil {
					log.WithError(err).Warnf("failed caching audio file")
				}
			})
		}

		httpStream.BindLoadContext(ctx)
		rawStream = httpStream
		p.events.PostStreamInitHttpChunkReader(playbackId, httpStream)
	}

	decryptedStream, err := audio.NewAesAudioDecryptor(rawStream, audioKey)
	if err != nil {
		_ = rawStream.Close()
		return nil, fmt.Errorf("failed intializing audio decryptor: %w", err)
	}

	var stream librespot.AudioSource
	var succeeded bool
	defer func() {
		if !succeeded {
			_ = decryptedStream.Close()
		}
	}()

	audioFormat := GetAudioFileFormatAudioFormat(*file.Format)
	if audioFormat == AudioFormatOGGVorbis {
		audioStream, meta, err := vorbis.ExtractMetadataPage(p.log, decryptedStream, rawStream.Size())
		if err != nil {
			return nil, fmt.Errorf("failed reading metadata page: %w", err)
		}

		vorbisStream, err := vorbis.New(log, audioStream, meta, normalisationFactor)
		if err != nil {
			return nil, fmt.Errorf("failed initializing ogg vorbis stream: %w", err)
		}

		if vorbisStream.SampleRate != SampleRate {
			_ = vorbisStream.Close()
			return nil, fmt.Errorf("unsupported sample rate: %d", vorbisStream.SampleRate)
		} else if vorbisStream.Channels != Channels {
			_ = vorbisStream.Close()
			return nil, fmt.Errorf("unsupported channels: %d", vorbisStream.Channels)
		}

		stream = vorbisStream
	} else if audioFormat == AudioFormatFLAC {
		audioStream := io.NewSectionReader(decryptedStream, 0, rawStream.Size())
		flacStream, err := flac.New(log, audioStream, normalisationFactor)
		if err != nil {
			return nil, fmt.Errorf("failed initializing flac stream: %w", err)
		}

		if flacStream.SampleRate != SampleRate {
			_ = flacStream.Close()
			return nil, fmt.Errorf("unsupported sample rate: %d", flacStream.SampleRate)
		} else if flacStream.Channels != Channels {
			_ = flacStream.Close()
			return nil, fmt.Errorf("unsupported channels: %d", flacStream.Channels)
		}

		stream = flacStream
	} else {
		return nil, fmt.Errorf("unsupported audio format: %s", *file.Format)
	}

	// Seek to the correct position if needed.
	if position := StartPosition(mediaPosition, int64(media.Duration())); position > 0 {
		if err := stream.SetPositionMs(position); err != nil {
			if closer, ok := stream.(io.Closer); ok {
				_ = closer.Close()
			}
			return nil, fmt.Errorf("failed seeking stream: %w", err)
		}
	} else if mediaPosition > 0 {
		log.Debugf("start position %dms is past the end (%dms), starting from the beginning", mediaPosition, media.Duration())
	}

	if httpStream, ok := rawStream.(*audio.HttpChunkedReader); ok {
		if err := httpStream.CompleteLoad(); err != nil {
			if closer, ok := stream.(io.Closer); ok {
				_ = closer.Close()
			}
			return nil, fmt.Errorf("failed completing stream load: %w", err)
		}
	}
	succeeded = true
	streamHandedOff = true
	result := WrapStream(playbackId, requestedId, stream, media, file, decryptedStream)
	if httpStream, ok := rawStream.(*audio.HttpChunkedReader); ok {
		result.cancelIO = httpStream.Cancel
	}
	return result, nil
}
