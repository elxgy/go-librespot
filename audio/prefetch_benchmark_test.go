//go:build test_unit

package audio

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	"go.uber.org/goleak"
)

func benchmarkRangeReads(b *testing.B, chunks int, readSize int, chunkDelay time.Duration) {
	data := make([]byte, chunks*DefaultChunkSize)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int
		if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil || start < 0 || end >= len(data) || start > end {
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}
		if chunkDelay > 0 && start > 0 {
			select {
			case <-time.After(chunkDelay):
			case <-r.Context().Done():
				return
			}
		}
		requests.Add(1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start : end+1])
	}))
	client := server.Client()
	runtime.GC()
	baseline := runtime.NumGoroutine()
	var peak atomic.Int64
	peak.Store(int64(baseline))
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				n := int64(runtime.NumGoroutine())
				for {
					cur := peak.Load()
					if n <= cur || peak.CompareAndSwap(cur, n) {
						break
					}
				}
				runtime.Gosched()
			}
		}
	}()

	buf := make([]byte, readSize)
	var beforeMem, afterMem runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&beforeMem)

	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for range b.N {
		reader, err := NewHttpChunkedReader(&librespot.NullLogger{}, client, server.URL)
		if err != nil {
			b.Fatal(err)
		}
		for {
			_, err := reader.Read(buf)
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
		if err := reader.Close(); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	runtime.ReadMemStats(&afterMem)
	close(stop)
	<-done
	client.CloseIdleConnections()
	server.Close()
	runtime.GC()
	endGoroutines := runtime.NumGoroutine()

	b.ReportMetric(float64(requests.Load())/float64(b.N), "requests/op")
	b.ReportMetric(float64(peak.Load()-int64(baseline)), "peak-goroutines-over-baseline")
	b.ReportMetric(float64(endGoroutines-baseline), "end-goroutines-over-baseline")
	b.ReportMetric(float64(afterMem.TotalAlloc-beforeMem.TotalAlloc)/float64(b.N), "memstats-total-alloc-B/op")
	b.ReportMetric(float64(afterMem.HeapInuse), "memstats-heap-inuse-B")
}

func BenchmarkNetworkPrefetch(b *testing.B) {
	b.Run("4KiB_4MiB", func(b *testing.B) {
		benchmarkRangeReads(b, 4, 4096, 0)
	})
	b.Run("4KiB_4MiB_5msDelay", func(b *testing.B) {
		benchmarkRangeReads(b, 4, 4096, 5*time.Millisecond)
	})
	b.Run("32KiB_4MiB", func(b *testing.B) {
		benchmarkRangeReads(b, 4, 32*1024, 0)
	})
}

func TestNetworkPrefetchBoundsGoroutinesUnderSmallReads(t *testing.T) {
	defer goleak.VerifyNone(t)

	data := make([]byte, 4*DefaultChunkSize)
	var requests atomic.Int64
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int
		if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil || start < 0 || end >= len(data) || start > end {
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}
		if start > 0 {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		requests.Add(1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start : end+1])
	}))
	client := server.Client()
	defer func() {
		client.CloseIdleConnections()
		server.Close()
	}()

	reader, err := NewHttpChunkedReader(&librespot.NullLogger{}, client, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()

	baseline := runtime.NumGoroutine()
	peak := baseline
	buf := make([]byte, 4096)
	for i := 0; i < DefaultChunkSize/len(buf); i++ {
		if _, err := reader.Read(buf); err != nil {
			t.Fatal(err)
		}
		if n := runtime.NumGoroutine(); n > peak {
			peak = n
		}
	}
	close(release)
	if _, err := io.Copy(io.Discard, reader); err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if delta := peak - baseline; delta > 32 {
		t.Fatalf("prefetch goroutines spiked by %d over baseline %d", delta, baseline)
	}
	if got := requests.Load(); got != 4 {
		t.Fatalf("got %d range requests, want 4", got)
	}
}
