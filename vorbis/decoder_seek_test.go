//go:build test_unit

package vorbis

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/audio"
)

func TestSeekNearEndAcceptsEOF(t *testing.T) {
	data, err := os.ReadFile("testdata/sine.ogg")
	if err != nil {
		t.Fatal(err)
	}
	input := io.NewSectionReader(bytes.NewReader(data), 0, int64(len(data)))
	seekTable := make([]int32, 100)
	for i := range seekTable {
		seekTable[i] = 100000
	}
	meta := &MetadataPage{seekSamples: 11025, seekSize: uint32(len(data)), seekTable: seekTable}
	decoder, err := New(&librespot.NullLogger{}, input, meta, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	if err := decoder.SetPositionMs(249); err != nil {
		t.Fatalf("seek near EOF: %v", err)
	}
}

func TestReadDecodesFinalPartialChunkBeforeEOF(t *testing.T) {
	data, err := os.ReadFile("testdata/sine.ogg")
	if err != nil {
		t.Fatal(err)
	}
	input := io.NewSectionReader(bytes.NewReader(data), 0, int64(len(data)))
	decoder, err := New(&librespot.NullLogger{}, input, &MetadataPage{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()

	buf := make([]float32, 1024)
	total := 0
	for {
		n, err := decoder.Read(buf)
		total += n
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
	}
	if total == 0 {
		t.Fatal("decoded zero samples from final partial chunk")
	}
}

func TestDecoderPropagatesTruncatedLaterRange(t *testing.T) {
	data, err := os.ReadFile("testdata/sine.ogg")
	if err != nil {
		t.Fatal(err)
	}
	first := make([]byte, audio.DefaultChunkSize)
	copy(first, data)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-1048575" {
			w.Header().Set("Content-Range", "bytes 0-1048575/1049599")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(first)
			return
		}
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("truncated"))
	}))
	defer server.Close()
	input, err := audio.NewHttpChunkedReader(&librespot.NullLogger{}, server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	decoder, err := New(&librespot.NullLogger{}, input, &MetadataPage{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	if _, err := input.Seek(audio.DefaultChunkSize, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.readChunk(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("readChunk error = %v, want upstream truncation", err)
	}
}
