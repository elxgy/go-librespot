//go:build test_unit

package audio

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/cache"
)

func encryptTestAudio(t *testing.T, plaintext, key []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	iv := append([]byte(nil), baseIv...)
	out := make([]byte, len(plaintext))
	cipher.NewCTR(block, iv).XORKeyStream(out, plaintext)
	return out
}

func assertNoTempFiles(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".tmp") {
			t.Fatalf("stale temp cache file left behind: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assertCachedBytes(t *testing.T, diskCache *cache.Cache, fileID, want []byte) {
	t.Helper()
	r, ok := diskCache.File(fileID)
	if !ok {
		t.Fatalf("expected cached file %x", fileID)
	}
	if closer, ok := r.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}
	got := make([]byte, r.Size())
	if _, err := r.ReadAt(got, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("cached bytes for %x modified or mismatched", fileID)
	}
}

func TestLaterRangeStallCancelAndRefusalPreserveEncryptedCache(t *testing.T) {
	prevTimeout := chunkReadTimeout
	chunkReadTimeout = 120 * time.Millisecond
	t.Cleanup(func() { chunkReadTimeout = prevTimeout })

	key := bytes.Repeat([]byte{0x5a}, 16)
	plaintext := make([]byte, DefaultChunkSize+4096)
	for i := range plaintext {
		plaintext[i] = byte((i*31 + 7) % 251)
	}
	ciphertext := encryptTestAudio(t, plaintext, key)

	targetID := bytes.Repeat([]byte{0x12}, 20)
	otherID := bytes.Repeat([]byte{0x34}, 20)
	otherCiphertext := bytes.Repeat([]byte{0x7f}, 2048)

	newCache := func(t *testing.T) (*cache.Cache, string) {
		t.Helper()
		dir := t.TempDir()
		c, err := cache.New(&librespot.NullLogger{}, dir, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.SaveFile(otherID, bytes.NewReader(otherCiphertext)); err != nil {
			t.Fatal(err)
		}
		return c, dir
	}

	writeRange := func(w http.ResponseWriter, start, end int) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(ciphertext)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(ciphertext[start : end+1])
	}

	for _, midBody := range []bool{false, true} {
		name := "stalled_before_headers"
		if midBody {
			name = "stalled_mid_body"
		}
		t.Run(name, func(t *testing.T) {
			diskCache, cacheDir := newCache(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == fmt.Sprintf("bytes=0-%d", DefaultChunkSize-1) {
					writeRange(w, 0, DefaultChunkSize-1)
					return
				}
				if midBody {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", DefaultChunkSize, len(ciphertext)-1, len(ciphertext)))
					w.Header().Set("Content-Length", fmt.Sprintf("%d", len(ciphertext)-DefaultChunkSize))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(ciphertext[DefaultChunkSize : DefaultChunkSize+512])
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			defer server.Close()

			reader, err := NewHttpChunkedReaderContext(context.Background(), &librespot.NullLogger{}, server.Client(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			var saved atomic.Bool
			reader.OnComplete(func(r io.ReaderAt, size int64) {
				saved.Store(true)
				_ = diskCache.SaveFile(targetID, io.NewSectionReader(r, 0, size))
			})
			dec, err := NewAesAudioDecryptor(reader, key)
			if err != nil {
				t.Fatal(err)
			}

			buf0 := make([]byte, 512)
			if _, err := dec.ReadAt(buf0, 0); err != nil {
				t.Fatalf("chunk 0 read failed: %v", err)
			}
			if !bytes.Equal(buf0, plaintext[:512]) {
				t.Fatal("chunk 0 plaintext mismatch")
			}

			start := time.Now()
			_, err = dec.ReadAt(make([]byte, 64), DefaultChunkSize)
			elapsed := time.Since(start)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("stalled later range got %v, want context.DeadlineExceeded", err)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("stalled later range took %v, expected bounded deadline", elapsed)
			}
			if err := dec.Close(); err != nil {
				t.Fatal(err)
			}
			if saved.Load() {
				t.Fatal("OnComplete fired despite stalled later chunk")
			}
			if _, ok := diskCache.File(targetID); ok {
				t.Fatal("incomplete target file appeared in encrypted cache")
			}
			assertNoTempFiles(t, cacheDir)
			assertCachedBytes(t, diskCache, otherID, otherCiphertext)
		})
	}

	t.Run("cancelled_on_close", func(t *testing.T) {
		diskCache, cacheDir := newCache(t)
		chunk1Started := make(chan struct{}, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") == fmt.Sprintf("bytes=0-%d", DefaultChunkSize-1) {
				writeRange(w, 0, DefaultChunkSize-1)
				return
			}
			select {
			case chunk1Started <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		}))
		defer server.Close()

		// Use a longer timeout here so Close() wins instead of deadline.
		chunkReadTimeout = 5 * time.Second
		defer func() { chunkReadTimeout = 120 * time.Millisecond }()

		reader, err := NewHttpChunkedReaderContext(context.Background(), &librespot.NullLogger{}, server.Client(), server.URL)
		if err != nil {
			t.Fatal(err)
		}
		reader.OnComplete(func(r io.ReaderAt, size int64) {
			_ = diskCache.SaveFile(targetID, io.NewSectionReader(r, 0, size))
		})
		dec, err := NewAesAudioDecryptor(reader, key)
		if err != nil {
			t.Fatal(err)
		}

		readErr := make(chan error, 1)
		go func() {
			_, err := dec.ReadAt(make([]byte, 64), DefaultChunkSize)
			readErr <- err
		}()
		select {
		case <-chunk1Started:
		case <-time.After(2 * time.Second):
			t.Fatal("chunk 1 request did not start")
		}
		if err := dec.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-readErr:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("cancelled later range got %v, want net.ErrClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ReadAt did not unblock after Close")
		}
		if _, ok := diskCache.File(targetID); ok {
			t.Fatal("cancelled target file appeared in encrypted cache")
		}
		assertNoTempFiles(t, cacheDir)
		assertCachedBytes(t, diskCache, otherID, otherCiphertext)
	})

	for _, statusCode := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprintf("refused_%d_then_fresh_recovery", statusCode), func(t *testing.T) {
			diskCache, cacheDir := newCache(t)
			var refusedChunk1Calls atomic.Int32
			var failChunk1 atomic.Bool
			failChunk1.Store(true)

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var start, end int
				if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if start > 0 && failChunk1.Load() {
					refusedChunk1Calls.Add(1)
					w.WriteHeader(statusCode)
					return
				}
				writeRange(w, start, end)
			}))
			defer server.Close()

			reader, err := NewHttpChunkedReaderContext(context.Background(), &librespot.NullLogger{}, server.Client(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			reader.OnComplete(func(r io.ReaderAt, size int64) {
				_ = diskCache.SaveFile(targetID, io.NewSectionReader(r, 0, size))
			})
			dec, err := NewAesAudioDecryptor(reader, key)
			if err != nil {
				t.Fatal(err)
			}

			_, err = dec.ReadAt(make([]byte, 64), DefaultChunkSize)
			var statusErr *librespot.HTTPStatusError
			if !errors.As(err, &statusErr) || statusErr.StatusCode != statusCode {
				t.Fatalf("got %v, want typed HTTPStatusError %d", err, statusCode)
			}
			if err := dec.Close(); err != nil {
				t.Fatal(err)
			}
			if got := refusedChunk1Calls.Load(); got != 1 {
				t.Fatalf("chunk 1 requested %d times on %d refusal, want 1 (no retries/refresh)", got, statusCode)
			}
			if _, ok := diskCache.File(targetID); ok {
				t.Fatal("refused target file appeared in encrypted cache")
			}
			assertNoTempFiles(t, cacheDir)
			assertCachedBytes(t, diskCache, otherID, otherCiphertext)

			// Fresh-stream recovery writes exact encrypted bytes under targetID.
			failChunk1.Store(false)
			chunkReadTimeout = 5 * time.Second
			defer func() { chunkReadTimeout = 120 * time.Millisecond }()

			fresh, err := NewHttpChunkedReaderContext(context.Background(), &librespot.NullLogger{}, server.Client(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			savedCh := make(chan error, 1)
			fresh.OnComplete(func(r io.ReaderAt, size int64) {
				savedCh <- diskCache.SaveFile(targetID, io.NewSectionReader(r, 0, size))
			})
			freshDec, err := NewAesAudioDecryptor(fresh, key)
			if err != nil {
				t.Fatal(err)
			}

			gotPlain := make([]byte, len(plaintext))
			if _, err := freshDec.ReadAt(gotPlain, 0); err != nil {
				t.Fatalf("fresh recovery read failed: %v", err)
			}
			if !bytes.Equal(gotPlain, plaintext) {
				t.Fatal("fresh recovery decrypted plaintext mismatch")
			}
			select {
			case err := <-savedCh:
				if err != nil {
					t.Fatalf("cache SaveFile failed: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("OnComplete cache write did not finish")
			}
			if err := freshDec.Close(); err != nil {
				t.Fatal(err)
			}

			assertNoTempFiles(t, cacheDir)
			assertCachedBytes(t, diskCache, otherID, otherCiphertext)
			assertCachedBytes(t, diskCache, targetID, ciphertext)

			cachedReader, ok := diskCache.File(targetID)
			if !ok {
				t.Fatal("targetID missing from cache after recovery")
			}
			if closer, ok := cachedReader.(io.Closer); ok {
				defer func() { _ = closer.Close() }()
			}
			cachedDec, err := NewAesAudioDecryptor(cachedReader, key)
			if err != nil {
				t.Fatal(err)
			}
			gotFromCache := make([]byte, len(plaintext))
			if _, err := cachedDec.ReadAt(gotFromCache, 0); err != nil {
				t.Fatalf("decrypting cached file failed: %v", err)
			}
			if !bytes.Equal(gotFromCache, plaintext) {
				t.Fatal("cached encrypted file did not decrypt back to original plaintext")
			}
		})
	}
}
