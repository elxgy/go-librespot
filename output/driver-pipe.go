package output

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"syscall"

	librespot "github.com/elxgy/go-librespot"
)

type pipeOutput struct {
	reader librespot.Float32Reader
	file   *os.File

	lock sync.Mutex
	cond *sync.Cond

	externalVolume bool

	volume       float32
	paused       bool
	closed       bool
	epoch        uint64
	discardEpoch uint64

	volumeUpdate chan float32
	err          chan error

	transform func([]float32, []byte) int
}

const maxSampleValueS16 = float32(0x7fff) / float32(0x8000)

func clampSample(f, max float32) float32 {
	if f < -1 {
		return -1
	}
	if f > max {
		return max
	}
	return f
}

func newPipeTransform(format string) (func([]float32, []byte) int, error) {
	switch format {
	case "s16le":
		return func(in []float32, out []byte) int {
			for i := range in {
				sample := int16(clampSample(in[i], maxSampleValueS16) * 32768)
				binary.LittleEndian.PutUint16(out[i*2:], uint16(sample))
			}
			return len(in) * 2
		}, nil
	case "s32le":
		return func(in []float32, out []byte) int {
			for i := range in {
				sample := int32(float64(clampSample(in[i], 1)) * 2147483647)
				binary.LittleEndian.PutUint32(out[i*4:], uint32(sample))
			}
			return len(in) * 4
		}, nil
	case "f32le":
		return func(in []float32, out []byte) int {
			for i := range in {
				sample := math.Float32bits(in[i])
				binary.LittleEndian.PutUint32(out[i*4:], sample)
			}
			return len(in) * 4
		}, nil
	default:
		return nil, fmt.Errorf("unknown output pipe format: %s", format)
	}
}

func newPipeOutput(opts *NewOutputOptions) (out *pipeOutput, err error) {
	out = &pipeOutput{
		reader:         opts.Reader,
		volume:         opts.InitialVolume,
		err:            make(chan error, 2),
		externalVolume: opts.ExternalVolume,
		volumeUpdate:   opts.VolumeUpdate,
	}

	out.cond = sync.NewCond(&out.lock)

	out.transform, err = newPipeTransform(opts.OutputPipeFormat)
	if err != nil {
		return nil, err
	}

	// Open the FIFO for writing as non-blocking to cause an error if there is no reader.
	out.file, err = os.OpenFile(opts.OutputPipe, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to open fifo: %w", err)
	}

	// Restore blocking mode now that we are sure we have a reader.
	if err := syscall.SetNonblock(int(out.file.Fd()), false); err != nil {
		return nil, fmt.Errorf("failed to set blocking mode on fifo: %w", err)
	}

	go out.outputLoop()

	return out, nil
}

func (out *pipeOutput) outputLoop() {
	floats := make([]float32, 4*1024)
	bytes := make([]byte, 4*len(floats)) // times four is the biggest we can get

	for {
		out.lock.Lock()

		for out.paused && !out.closed {
			out.cond.Wait()
		}

		if out.closed {
			out.lock.Unlock()
			break
		}
		readEpoch := out.epoch
		readDiscardEpoch := out.discardEpoch
		out.lock.Unlock()

		// Read without holding the lock: a stalled CDN read would otherwise
		// block pause/close for the whole decode+network duration.
		readResult := ReadSamples(out.reader, floats)
		n, err := readResult.N, readResult.Err

		out.lock.Lock()
		if out.closed {
			out.lock.Unlock()
			break
		}
		if readDiscardEpoch != out.discardEpoch {
			out.lock.Unlock()
			continue
		}

		// Apply volume.
		if !out.externalVolume {
			// Map volume (in percent) to what is perceived as linear by
			// humans. This is the same as math.Pow(out.volume, 2) but simpler.
			volume := out.volume * out.volume

			for i := range n {
				floats[i] *= volume
			}
		}

		if n > 0 {
			nn := out.transform(floats[:n], bytes)
			_, err := out.file.Write(bytes[:nn])
			if err != nil {
				out.err <- TagOutputError(readResult, err)
				out.closed = true
				out.epoch++
				out.lock.Unlock()
				break
			}
		}

		if errors.Is(err, io.EOF) {
			// Reached EOF, move to a "paused" state.
			if readEpoch == out.epoch {
				out.paused = true
			}
		} else if err != nil {
			// Got some other error. Close the output and report the error.
			out.err <- TagOutputError(readResult, err)
			out.closed = true
			out.epoch++
			out.lock.Unlock()
			break
		}

		out.lock.Unlock()
	}

	_ = out.Close()
}

func (out *pipeOutput) Pause() error {
	out.lock.Lock()
	defer out.lock.Unlock()

	if out.closed {
		return nil
	}

	out.paused = true
	out.epoch++
	out.cond.Signal()
	return nil
}

func (out *pipeOutput) Resume() error {
	out.lock.Lock()
	defer out.lock.Unlock()

	if out.closed {
		return nil
	}

	out.paused = false
	out.epoch++
	out.cond.Signal()
	return nil
}

func (out *pipeOutput) Drop() error {
	out.lock.Lock()
	out.epoch++
	out.discardEpoch++
	out.lock.Unlock()
	return nil
}

func (out *pipeOutput) DelayMs() (int64, error) {
	return 0, nil
}

func (out *pipeOutput) SetVolume(vol float32) {
	if vol < 0 || vol > 1 {
		panic(fmt.Sprintf("invalid volume value: %0.2f", vol))
	}

	out.lock.Lock()
	if vol == out.volume {
		out.lock.Unlock()
		return
	}
	out.volume = vol
	out.lock.Unlock()
	sendVolumeUpdate(out.volumeUpdate, vol)
}

func (out *pipeOutput) Error() <-chan error {
	// No need to lock here (out.err is only set in newOutput).
	return out.err
}

func (out *pipeOutput) Closed() bool {
	out.lock.Lock()
	defer out.lock.Unlock()
	return out.closed
}

func (out *pipeOutput) Close() error {
	out.lock.Lock()
	defer out.lock.Unlock()

	if out.closed && out.file == nil {
		return nil
	}

	out.closed = true
	out.epoch++
	out.discardEpoch++
	if out.file != nil {
		_ = out.file.Close()
		out.file = nil
	}
	out.cond.Signal()

	return nil
}
