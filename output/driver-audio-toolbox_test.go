//go:build darwin && test_unit

package output

import (
	"errors"
	"io"
	"testing"

	librespot "github.com/elxgy/go-librespot"
)

type toolboxScriptedReader struct {
	n   int
	err error
}

func (r toolboxScriptedReader) Read(samples []float32) (int, error) {
	for i := range samples[:r.n] {
		samples[i] = 0.5
	}
	return r.n, r.err
}

type toolboxTaggedSource struct{}

var _ librespot.AudioSource = toolboxTaggedSource{}

func (toolboxTaggedSource) Read([]float32) (int, error) { return 0, nil }
func (toolboxTaggedSource) SetPositionMs(int64) error   { return nil }
func (toolboxTaggedSource) PositionMs() int64           { return 0 }
func (toolboxTaggedSource) Close() error                { return nil }

type toolboxTaggedReader struct {
	n         int
	err       error
	source    librespot.AudioSource
	streamGen uint64
}

func (r toolboxTaggedReader) Read(samples []float32) (int, error) {
	for i := range samples[:r.n] {
		samples[i] = 0.5
	}
	return r.n, r.err
}

func (r toolboxTaggedReader) ReadWithOrigin(samples []float32) ReadResult {
	n, err := r.Read(samples)
	return ReadResult{
		N:         n,
		Err:       err,
		Source:    r.source,
		StreamGen: r.streamGen,
	}
}

// AudioQueue hands each of its few buffers back only through the callback,
// so a read must never leave one out: an empty or failed read plays silence
// instead, while EOF keeps the device cycling without reporting an error.
func TestAudioToolboxEveryReadFillsTheBuffer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reader  toolboxScriptedReader
		want    int
		silence bool
		failed  bool
	}{
		{"full", toolboxScriptedReader{n: 8}, 8, false, false},
		{"partial", toolboxScriptedReader{n: 3}, 3, false, false},
		{"empty at a track switch", toolboxScriptedReader{n: 0}, 8, true, false},
		{"failed", toolboxScriptedReader{n: 0, err: errors.New("boom")}, 8, true, true},
		{"samples with error", toolboxScriptedReader{n: 5, err: errors.New("boom")}, 5, false, true},
		{"last samples before EOF", toolboxScriptedReader{n: 5, err: io.EOF}, 5, false, false},
		{"empty EOF", toolboxScriptedReader{n: 0, err: io.EOF}, 8, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &toolboxOutput{reader: tc.reader, err: make(chan error, 1)}
			data := make([]float32, 8)
			for i := range data {
				data[i] = 1
			}
			got := out.readSamples(data)
			if got != tc.want {
				t.Fatalf("enqueues %d samples, want %d", got, tc.want)
			}
			for i, v := range data[:got] {
				if tc.silence {
					if v != 0 {
						t.Fatalf("sample %d = %v, want silence", i, v)
					}
				} else if v != 0.5 {
					t.Fatalf("sample %d = %v, want the read sample", i, v)
				}
			}
			select {
			case err := <-out.Error():
				if !tc.failed {
					t.Fatalf("unexpected error %v", err)
				}
			default:
				if tc.failed {
					t.Fatal("the read error was not reported")
				}
			}
		})
	}
}

func TestAudioToolboxReadSamplesPreservesTaggedError(t *testing.T) {
	boom := errors.New("boom")
	src := toolboxTaggedSource{}
	out := &toolboxOutput{
		reader: toolboxTaggedReader{n: 0, err: boom, source: src, streamGen: 11},
		err:    make(chan error, 1),
	}
	data := make([]float32, 8)
	for i := range data {
		data[i] = 1
	}

	if got := out.readSamples(data); got != len(data) {
		t.Fatalf("enqueues %d samples, want %d", got, len(data))
	}
	for i, v := range data {
		if v != 0 {
			t.Fatalf("sample %d = %v, want silence", i, v)
		}
	}

	select {
	case err := <-out.Error():
		if !errors.Is(err, boom) {
			t.Fatalf("got error %v, want %v", err, boom)
		}
		var identity StreamIdentity
		if !errors.As(err, &identity) {
			t.Fatalf("expected tagged OutputError, got %T", err)
		}
		gotSrc, gotGen := identity.StreamIdentity()
		if gotSrc != src || gotGen != 11 {
			t.Fatalf("stream identity = (%v, %d), want (%v, 11)", gotSrc, gotGen, src)
		}
	default:
		t.Fatal("tagged read error was not reported")
	}
}
