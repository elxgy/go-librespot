//go:build test_unit

package player

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/audio"
	"github.com/elxgy/go-librespot/playplay"
	downloadpb "github.com/elxgy/go-librespot/proto/spotify/download"
	extmetadatapb "github.com/elxgy/go-librespot/proto/spotify/extendedmetadata"
	metadatapb "github.com/elxgy/go-librespot/proto/spotify/metadata"
	streamingpb "github.com/elxgy/go-librespot/proto/spotify/streaming"
	"github.com/elxgy/go-librespot/spclient"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

const streamTestKey = "0123456789abcdef"

type streamTestPlugin struct{}

func (streamTestPlugin) IsSupported() bool { return true }
func (streamTestPlugin) GetVersion() int32 { return 1 }
func (streamTestPlugin) GetToken() []byte  { return []byte("test-token") }
func (streamTestPlugin) Deobfuscate([]byte, []byte) ([]byte, error) {
	return []byte(streamTestKey), nil
}

type streamTestEvents struct {
	EventManager
}

func (*streamTestEvents) PreStreamLoadNew([]byte, librespot.SpotifyId, int64) {}
func (*streamTestEvents) PostStreamResolveAudioFile([]byte, int32, *librespot.Media, *metadatapb.AudioFile) {
}
func (*streamTestEvents) PostStreamRequestAudioKey([]byte)                               {}
func (*streamTestEvents) PostStreamResolveStorage([]byte)                                {}
func (*streamTestEvents) PostStreamInitHttpChunkReader([]byte, *audio.HttpChunkedReader) {}

func installStreamTestPlugin(t *testing.T) {
	t.Helper()
	previous := playplay.Plugin
	playplay.Plugin = streamTestPlugin{}
	t.Cleanup(func() { playplay.Plugin = previous })
}

func newStreamTestPlayer(t *testing.T, cdnURL string) (*Player, *httptest.Server, librespot.SpotifyId) {
	t.Helper()
	gid := bytes.Repeat([]byte{0x42}, 16)
	fileID := bytes.Repeat([]byte{0x24}, 16)
	format := metadatapb.AudioFile_OGG_VORBIS_160
	track, err := anypb.New(&metadatapb.Track{
		Gid:      gid,
		Name:     ptr("stream context fixture"),
		Duration: ptr(int32(10_000)),
		File:     []*metadatapb.AudioFile{{FileId: fileID, Format: &format}},
	})
	if err != nil {
		t.Fatal(err)
	}
	trackID := librespot.SpotifyIdFromGid(librespot.SpotifyIdTypeTrack, gid)
	extensionResponse, err := proto.Marshal(&extmetadatapb.BatchedExtensionResponse{
		ExtendedMetadata: []*extmetadatapb.EntityExtensionDataArray{{
			ExtensionKind: extmetadatapb.ExtensionKind_TRACK_V4,
			ExtensionData: []*extmetadatapb.EntityExtensionData{{
				EntityUri:     trackID.Uri(),
				Header:        &extmetadatapb.EntityExtensionDataHeader{StatusCode: http.StatusOK},
				ExtensionData: track,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	storageResponse, err := proto.Marshal(&downloadpb.StorageResolveResponse{
		Result: downloadpb.StorageResolveResponse_CDN,
		Cdnurl: []string{cdnURL},
		Fileid: fileID,
	})
	if err != nil {
		t.Fatal(err)
	}
	playPlayResponse, err := proto.Marshal(&streamingpb.PlayPlayLicenseResponse{ObfuscatedKey: []byte("opaque")})
	if err != nil {
		t.Fatal(err)
	}
	spServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		switch {
		case r.URL.Path == "/extended-metadata/v0/extended-metadata":
			body = extensionResponse
		case strings.HasPrefix(r.URL.Path, "/storage-resolve/v2/files/audio/interactive/"):
			body = storageResponse
		case strings.HasPrefix(r.URL.Path, "/playplay/v1/key/"):
			body = playPlayResponse
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	t.Cleanup(spServer.Close)
	sp, err := spclient.NewSpclient(
		context.Background(),
		&librespot.NullLogger{},
		spServer.Client(),
		func(context.Context) string { return strings.TrimPrefix(spServer.URL, "https://") },
		func(context.Context, bool) (string, error) { return "test-access-token", nil },
		"test-device",
		"test-client-token",
	)
	if err != nil {
		t.Fatal(err)
	}
	country := "US"
	return &Player{
		log:           &librespot.NullLogger{},
		sp:            sp,
		events:        &streamTestEvents{},
		cdnQuarantine: make(map[string]time.Time),
		countryCode:   atomicString(&country),
	}, spServer, trackID
}

func atomicString(value *string) atomic.Pointer[string] {
	var result atomic.Pointer[string]
	result.Store(value)
	return result
}

func streamTestOgg(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../vorbis/testdata/sine.ogg")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func streamTestMetadataPage(seekSamples, seekSize uint32, seekIndex byte) []byte {
	seekSegment := bytes.NewBuffer(nil)
	seekSegment.WriteByte(0)
	_ = binary.Write(seekSegment, binary.LittleEndian, seekSamples)
	_ = binary.Write(seekSegment, binary.LittleEndian, seekSize)
	seekSegment.WriteByte(0)
	for range 100 {
		seekSegment.WriteByte(seekIndex)
	}

	packet := bytes.NewBuffer(nil)
	packet.WriteByte(0x81)
	_ = binary.Write(packet, binary.LittleEndian, uint16(seekSegment.Len()))
	packet.Write(seekSegment.Bytes())
	_ = binary.Write(packet, binary.LittleEndian, uint16(17))
	packet.WriteByte(1)
	for range 4 {
		_ = binary.Write(packet, binary.LittleEndian, float32(0))
	}
	_ = binary.Write(packet, binary.LittleEndian, uint16(5))
	packet.WriteByte(2)
	_ = binary.Write(packet, binary.LittleEndian, int32(-1))

	page := make([]byte, 27+1+packet.Len())
	copy(page, "OggS")
	page[4] = 0
	page[5] = 2
	binary.LittleEndian.PutUint32(page[14:18], 0x12345678)
	binary.LittleEndian.PutUint32(page[18:22], 0)
	page[26] = 1
	page[27] = byte(packet.Len())
	copy(page[28:], packet.Bytes())
	binary.LittleEndian.PutUint32(page[22:26], oggPageChecksum(page))
	return page
}

func oggPageChecksum(page []byte) uint32 {
	var checksum uint32
	for _, b := range page {
		checksum ^= uint32(b) << 24
		for range 8 {
			if checksum&0x80000000 != 0 {
				checksum = checksum<<1 ^ 0x04c11db7
			} else {
				checksum <<= 1
			}
		}
	}
	return checksum
}

func encryptStreamTestAudio(t *testing.T, plaintext []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher([]byte(streamTestKey))
	if err != nil {
		t.Fatal(err)
	}
	iv := []byte{0x72, 0xe0, 0x67, 0xfb, 0xdd, 0xcb, 0xcf, 0x77, 0xeb, 0xe8, 0xbc, 0x64, 0x3f, 0x63, 0x0d, 0x93}
	ciphertext := make([]byte, len(plaintext))
	cipher.NewCTR(block, iv).XORKeyStream(ciphertext, plaintext)
	return ciphertext
}

func streamTestRange(w http.ResponseWriter, start int64, total int64, body []byte) {
	w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(start+int64(len(body))-1, 10)+"/"+strconv.FormatInt(total, 10))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(body)
}

func TestNewStreamLoadContextCancelsStalledSeekBeyondFirstChunk(t *testing.T) {
	installStreamTestPlugin(t)
	const totalSize = 12 * audio.DefaultChunkSize
	targetStarted := make(chan int64, 1)
	firstChunk := make([]byte, audio.DefaultChunkSize)
	metadataPage := streamTestMetadataPage(441_000, totalSize-uint32(len(firstChunk)), 64)
	copy(firstChunk, encryptStreamTestAudio(t, append(metadataPage, streamTestOgg(t)...)))
	cdnServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		index := start / audio.DefaultChunkSize
		if index == 0 {
			streamTestRange(w, start, totalSize, firstChunk)
			return
		}
		if index >= 4 {
			select {
			case targetStarted <- index:
			default:
			}
			w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.FormatInt(totalSize, 10))
			w.WriteHeader(http.StatusPartialContent)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		streamTestRange(w, start, totalSize, make([]byte, end-start+1))
	}))
	defer cdnServer.Close()
	p, _, trackID := newStreamTestPlayer(t, cdnServer.URL)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := p.NewStream(ctx, cdnServer.Client(), trackID, 160, 9_000)
		result <- err
	}()
	select {
	case index := <-targetStarted:
		if index < 4 {
			t.Fatalf("stalled range index = %d, want initial seek beyond prefetched chunks", index)
		}
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("NewStream did not reach the stalled seek range")
	}
	started := time.Now()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("NewStream error = %v, want context cancellation", err)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("load cancellation took %s, want under one second", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("NewStream remained blocked on the later CDN range after load cancellation")
	}
}

func TestNewStreamPlaybackSurvivesLoadContextCancellationAfterHandoff(t *testing.T) {
	installStreamTestPlugin(t)
	ogg := streamTestOgg(t)
	metadataPage := streamTestMetadataPage(441_000, uint32(len(ogg)), 0)
	plaintext := append(metadataPage, ogg...)
	ciphertext := encryptStreamTestAudio(t, plaintext)
	cdnServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		streamTestRange(w, 0, int64(len(ciphertext)), ciphertext)
	}))
	defer cdnServer.Close()
	p, _, trackID := newStreamTestPlayer(t, cdnServer.URL)
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := p.NewStream(ctx, cdnServer.Client(), trackID, 160, 0)
	if err != nil {
		t.Fatalf("NewStream failed: %v", err)
	}
	defer stream.Close()
	cancel()
	pcm := make([]float32, 2048)
	n, err := stream.Source.Read(pcm)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("stream read after load cancellation: %v", err)
	}
	if n == 0 {
		t.Fatal("stream produced no PCM after load context was canceled")
	}
}
