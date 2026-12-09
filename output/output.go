package output

import (
	"errors"
	"fmt"

	librespot "github.com/elxgy/go-librespot"
)

type Output interface {
	// Pause pauses the output.
	Pause() error

	// Resume resumes the output.
	Resume() error

	// Drop empties the audio buffer without waiting. It must not resume or
	// restart playback; the caller resumes explicitly when needed.
	Drop() error

	// DelayMs returns the output device delay in milliseconds.
	DelayMs() (int64, error)

	// SetVolume sets the volume (0-1).
	SetVolume(vol float32)

	// Error returns the error that stopped the device (if any).
	Error() <-chan error

	// Closed reports whether the output device has exited (EOF or error)
	// and can no longer produce audio; callers must create a new output.
	Closed() bool

	// Close closes the output.
	Close() error
}

type StreamIdentity interface {
	StreamIdentity() (librespot.AudioSource, uint64)
}

type ReadResult struct {
	N            int
	Err          error
	Source       librespot.AudioSource
	StreamGen    uint64
	CompletionID uint64
}

type ReadResultReader interface {
	ReadWithOrigin([]float32) ReadResult
}

type OutputError struct {
	Source       librespot.AudioSource
	StreamGen    uint64
	CompletionID uint64
	Err          error
}

func (e *OutputError) Error() string { return e.Err.Error() }
func (e *OutputError) Unwrap() error { return e.Err }
func (e *OutputError) StreamIdentity() (librespot.AudioSource, uint64) {
	return e.Source, e.StreamGen
}

func ReadSamples(reader librespot.Float32Reader, samples []float32) ReadResult {
	if readerWithOrigin, ok := reader.(ReadResultReader); ok {
		return readerWithOrigin.ReadWithOrigin(samples)
	}
	n, err := reader.Read(samples)
	return ReadResult{N: n, Err: err}
}

func TagOutputError(result ReadResult, err error) error {
	if err == nil {
		return nil
	}
	var tagged StreamIdentity
	if errors.As(err, &tagged) {
		return err
	}
	if result.Source == nil || result.StreamGen == 0 {
		return err
	}
	return &OutputError{
		Source:       result.Source,
		StreamGen:    result.StreamGen,
		CompletionID: result.CompletionID,
		Err:          err,
	}
}

type NewOutputOptions struct {
	Log librespot.Logger

	// Backend is the audio backend to use (also, pulseaudio, etc).
	Backend string

	// Reader provides data for the output device.
	//
	// The format of data is as follows:
	//
	//	[data]      = [sample 1] [sample 2] [sample 3] ...
	//	[sample *]  = [channel 1] [channel 2] ...
	//	[channel *] = [byte 1] [byte 2] ...
	//
	// Byte ordering is little endian.
	Reader librespot.Float32Reader

	// SampleRate specifies the number of samples that should be played during one second.
	// Usual numbers are 44100 or 48000. One context has only one sample rate. You cannot play multiple audio
	// sources with different sample rates at the same time.
	SampleRate int

	// ChannelCount specifies the number of channels. One channel is mono playback. Two
	// channels are stereo playback. No other values are supported.
	ChannelCount int

	// Device specifies the audio device name.
	//
	// This feature is support only for the alsa backend.
	Device string

	// Mixer specifies the audio mixer name.
	//
	// This feature is support only for the alsa backend.
	Mixer string
	// Control specifies the mixer control name
	//
	// This only works in combination with Mixer
	Control string

	// BufferTimeMicro is the buffer time in microseconds.
	//
	// This is only supported on the alsa backend.
	BufferTimeMicro int

	// PeriodCount is the number of periods to request.
	//
	// This is only supported on the alsa backend.
	PeriodCount int

	// InitialVolume specifies the initial output volume.
	//
	// This is only supported on the alsa backend. The PulseAudio backend uses
	// the PulseAudio default volume.
	InitialVolume float32

	// ExternalVolume specifies, if the volume is controlled outside the app.
	//
	// This is only supported on the alsa and pipe backends.
	// The PulseAudio backend always uses external volume.
	ExternalVolume bool

	// VolumeUpdate is a channel on which volume updates will be sent back to
	// Spotify. All updates come through this channel, including those sent by
	// Spotify.
	// This must be a buffered channel.
	VolumeUpdate chan float32

	// OutputPipe is the path to the output pipe.
	//
	// This is only supported on the pipe backend.
	OutputPipe string

	// OutputPipeFormat is the format of the output pipe.
	// Available formats are: "s16le", "s32le", "f32le". Default is "s16le".
	//
	// This is only supported on the pipe backend.
	OutputPipeFormat string
}

func NewOutput(options *NewOutputOptions) (Output, error) {
	switch options.Backend {
	case "alsa":
		out, err := newAlsaOutput(options)
		if err != nil {
			return nil, err
		}
		return out, nil
	case "pulseaudio":
		out, err := newPulseAudioOutput(options)
		if err != nil {
			return nil, err
		}
		return out, nil
	case "pipe":
		out, err := newPipeOutput(options)
		if err != nil {
			return nil, err
		}
		return out, nil
	case "audio-toolbox":
		out, err := newAudioToolboxOutput(options)
		if err != nil {
			return nil, err
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unknown audio backend: %s", options.Backend)
	}
}

// Do a non-blocking send on the channel to send a volume update.
// The channel must be a buffered channel, and this function must not be run
// concurrently. If so, it will do a non-blocking send removing old values from
// the start of the queue.
func sendVolumeUpdate(ch chan float32, val float32) {
	if cap(ch) == 0 {
		panic("channel must be buffered") // sanity check
	}

	// If there is a value in the channel buffer, remove it.
	select {
	case <-ch:
	default:
	}

	// Send the new value.
	// This should be non-blocking, assuming there's only a single call to
	// sendVolumeUpdate at a time.
	ch <- val
}
