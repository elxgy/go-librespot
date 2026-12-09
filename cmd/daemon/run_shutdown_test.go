//go:build test_unit

package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/ap"
	"github.com/elxgy/go-librespot/audio"
	"github.com/elxgy/go-librespot/dealer"
	"github.com/elxgy/go-librespot/mpris"
	"github.com/elxgy/go-librespot/output"
	"github.com/elxgy/go-librespot/player"
	"github.com/elxgy/go-librespot/playplay"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	downloadpb "github.com/elxgy/go-librespot/proto/spotify/download"
	extmetadatapb "github.com/elxgy/go-librespot/proto/spotify/extendedmetadata"
	metadatapb "github.com/elxgy/go-librespot/proto/spotify/metadata"
	streamingpb "github.com/elxgy/go-librespot/proto/spotify/streaming"
	"github.com/elxgy/go-librespot/spclient"
	"github.com/elxgy/go-librespot/tracks"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

type daemonStreamPlugin struct{}

func (daemonStreamPlugin) IsSupported() bool { return true }
func (daemonStreamPlugin) GetVersion() int32 { return 1 }
func (daemonStreamPlugin) GetToken() []byte  { return []byte("test-token") }
func (daemonStreamPlugin) Deobfuscate([]byte, []byte) ([]byte, error) {
	return []byte("0123456789abcdef"), nil
}

type daemonRunEvents struct {
	player.EventManager
	readers       chan *audio.HttpChunkedReader
	primaryLoaded chan struct{}
}

func (*daemonRunEvents) PreStreamLoadNew([]byte, librespot.SpotifyId, int64) {}
func (*daemonRunEvents) PostStreamResolveAudioFile([]byte, int32, *librespot.Media, *metadatapb.AudioFile) {
}
func (*daemonRunEvents) PostStreamRequestAudioKey([]byte) {}
func (*daemonRunEvents) PostStreamResolveStorage([]byte)  {}
func (e *daemonRunEvents) PostStreamInitHttpChunkReader(_ []byte, reader *audio.HttpChunkedReader) {
	e.readers <- reader
}
func (*daemonRunEvents) OnPrimaryStreamUnload(*player.Stream, int64) {}
func (e *daemonRunEvents) PostPrimaryStreamLoad(*player.Stream, bool) {
	e.primaryLoaded <- struct{}{}
}
func (*daemonRunEvents) OnPlayerPlay(*player.Stream, string, bool, *connectpb.PlayOrigin, *connectpb.ProvidedTrack, int64) {
}
func (*daemonRunEvents) OnPlayerResume(*player.Stream, int64) {}
func (*daemonRunEvents) OnPlayerPause(*player.Stream, string, bool, *connectpb.PlayOrigin, *connectpb.ProvidedTrack, int64) {
}
func (*daemonRunEvents) OnPlayerSeek(*player.Stream, int64, int64)       {}
func (*daemonRunEvents) OnPlayerSkipForward(*player.Stream, int64, bool) {}
func (*daemonRunEvents) OnPlayerSkipBackward(*player.Stream, int64)      {}
func (*daemonRunEvents) OnPlayerEnd(*player.Stream, int64)               {}
func (*daemonRunEvents) Close()                                          {}

type daemonRunSession struct {
	client   *spclient.Spclient
	dealer   *dealer.Dealer
	ap       *ap.Accesspoint
	events   *daemonRunEvents
	closeOne sync.Once
}

func (s *daemonRunSession) ClientId() string             { return "test-client" }
func (s *daemonRunSession) Username() string             { return "test-user" }
func (*daemonRunSession) StoredCredentials() []byte      { return nil }
func (s *daemonRunSession) Spclient() *spclient.Spclient { return s.client }
func (*daemonRunSession) AudioKey() *audio.KeyProvider   { return nil }
func (s *daemonRunSession) Events() player.EventManager  { return s.events }
func (s *daemonRunSession) Dealer() *dealer.Dealer       { return s.dealer }
func (s *daemonRunSession) Accesspoint() *ap.Accesspoint { return s.ap }
func (*daemonRunSession) WebApi(context.Context, string, string, url.Values, http.Header, []byte) (*http.Response, error) {
	return nil, errors.New("unexpected web API request")
}
func (s *daemonRunSession) Close() {
	s.closeOne.Do(func() {
		s.dealer.Close()
		s.ap.Close()
		s.events.Close()
	})
}

type daemonPassiveOutput struct {
	reader    *audio.HttpChunkedReader
	source    librespot.Float32Reader
	errCh     chan error
	closed    atomic.Bool
	cancelled atomic.Bool
}

type daemonOutputGate struct {
	entered               chan struct{}
	release               chan struct{}
	outputOnce            sync.Once
	stallSecondFirstRange bool
	firstRangeCount       atomic.Int32
	nextRangeStarted      chan struct{}
	nextRangeCanceled     chan struct{}
	nextRangeStartedOnce  sync.Once
	nextRangeCanceledOnce sync.Once
}

func (o *daemonPassiveOutput) Pause() error            { return nil }
func (o *daemonPassiveOutput) Resume() error           { return nil }
func (o *daemonPassiveOutput) Drop() error             { return nil }
func (o *daemonPassiveOutput) DelayMs() (int64, error) { return 0, nil }
func (*daemonPassiveOutput) SetVolume(float32)         {}
func (o *daemonPassiveOutput) Error() <-chan error     { return o.errCh }
func (o *daemonPassiveOutput) Closed() bool            { return o.closed.Load() }
func (o *daemonPassiveOutput) Close() error {
	probe := make([]byte, 1)
	_, err := o.reader.ReadAt(probe, 0)
	o.cancelled.Store(errors.Is(err, net.ErrClosed))
	o.closed.Store(true)
	return nil
}

func daemonOggMetadataPage() []byte {
	seek := bytes.NewBuffer(nil)
	seek.WriteByte(0)
	_ = binary.Write(seek, binary.LittleEndian, uint32(441_000))
	_ = binary.Write(seek, binary.LittleEndian, uint32(1))
	seek.WriteByte(0)
	for range 100 {
		seek.WriteByte(0)
	}

	packet := bytes.NewBuffer(nil)
	packet.WriteByte(0x81)
	_ = binary.Write(packet, binary.LittleEndian, uint16(seek.Len()))
	packet.Write(seek.Bytes())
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
	page[5] = 2
	binary.LittleEndian.PutUint32(page[14:18], 0x12345678)
	page[26] = 1
	page[27] = byte(packet.Len())
	copy(page[28:], packet.Bytes())
	binary.LittleEndian.PutUint32(page[22:26], daemonOggChecksum(page))
	return page
}

func daemonOggChecksum(page []byte) uint32 {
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

func daemonEncrypt(data []byte) []byte {
	block, _ := aes.NewCipher([]byte("0123456789abcdef"))
	iv := []byte{0x72, 0xe0, 0x67, 0xfb, 0xdd, 0xcb, 0xcf, 0x77, 0xeb, 0xe8, 0xbc, 0x64, 0x3f, 0x63, 0x0d, 0x93}
	result := make([]byte, len(data))
	cipher.NewCTR(block, iv).XORKeyStream(result, data)
	return result
}

func daemonRange(w http.ResponseWriter, start, total int64, body []byte) {
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+int64(len(body))-1, total))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(body)
}

func newDaemonRunFixture(t *testing.T, gate *daemonOutputGate) (*AppPlayer, <-chan int64, <-chan struct{}, <-chan *daemonPassiveOutput) {
	t.Helper()
	previousPlugin := playplay.Plugin
	playplay.Plugin = daemonStreamPlugin{}
	t.Cleanup(func() { playplay.Plugin = previousPlugin })

	gid := bytes.Repeat([]byte{0x24}, 16)
	fileID := bytes.Repeat([]byte{0x36}, 16)
	format := metadatapb.AudioFile_OGG_VORBIS_160
	trackAny, err := anypb.New(&metadatapb.Track{
		Gid:      gid,
		Name:     proto.String("shutdown fixture"),
		Duration: proto.Int32(120_000),
		Artist:   []*metadatapb.Artist{{Name: proto.String("fixture artist")}},
		Album: &metadatapb.Album{
			Name: proto.String("fixture album"),
			Date: &metadatapb.Date{Year: proto.Int32(2026)},
		},
		Number:     proto.Int32(1),
		DiscNumber: proto.Int32(1),
		File:       []*metadatapb.AudioFile{{FileId: fileID, Format: &format}},
	})
	if err != nil {
		t.Fatal(err)
	}
	trackID := librespot.SpotifyIdFromGid(librespot.SpotifyIdTypeTrack, gid)
	trackURI := trackID.Uri()
	extensionBody, err := proto.Marshal(&extmetadatapb.BatchedExtensionResponse{
		ExtendedMetadata: []*extmetadatapb.EntityExtensionDataArray{{
			ExtensionKind: extmetadatapb.ExtensionKind_TRACK_V4,
			ExtensionData: []*extmetadatapb.EntityExtensionData{{
				EntityUri:     trackURI,
				Header:        &extmetadatapb.EntityExtensionDataHeader{StatusCode: http.StatusOK},
				ExtensionData: trackAny,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cdnTotal := int64(6 * audio.DefaultChunkSize)
	targetRanges := make(chan int64, audio.PrefetchCount)
	rangeCanceled := make(chan struct{}, audio.PrefetchCount)
	firstChunk := make([]byte, audio.DefaultChunkSize)
	ogg, err := io.ReadAll(mustOpenOgg(t))
	if err != nil {
		t.Fatal(err)
	}
	plain := append(daemonOggMetadataPage(), ogg...)
	copy(firstChunk, daemonEncrypt(plain))
	cdnServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if start == 0 {
			if gate != nil && gate.stallSecondFirstRange && gate.firstRangeCount.Add(1) > 1 {
				gate.nextRangeStartedOnce.Do(func() { close(gate.nextRangeStarted) })
				<-r.Context().Done()
				gate.nextRangeCanceledOnce.Do(func() { close(gate.nextRangeCanceled) })
				return
			}
			daemonRange(w, start, cdnTotal, firstChunk)
			return
		}
		index := start / audio.DefaultChunkSize
		select {
		case targetRanges <- index:
		default:
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, cdnTotal))
		w.WriteHeader(http.StatusPartialContent)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
		rangeCanceled <- struct{}{}
	}))
	t.Cleanup(cdnServer.Close)
	storageBody, err := proto.Marshal(&downloadpb.StorageResolveResponse{
		Result: downloadpb.StorageResolveResponse_CDN,
		Cdnurl: []string{cdnServer.URL},
		Fileid: fileID,
	})
	if err != nil {
		t.Fatal(err)
	}
	keyBody, err := proto.Marshal(&streamingpb.PlayPlayLicenseResponse{ObfuscatedKey: []byte("opaque")})
	if err != nil {
		t.Fatal(err)
	}
	spServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		switch {
		case r.URL.Path == "/extended-metadata/v0/extended-metadata":
			body = extensionBody
		case strings.HasPrefix(r.URL.Path, "/storage-resolve/v2/files/audio/interactive/"):
			body = storageBody
		case strings.HasPrefix(r.URL.Path, "/playplay/v1/key/"):
			body = keyBody
		default:
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	t.Cleanup(spServer.Close)
	client := spServer.Client()
	sp, err := spclient.NewSpclient(context.Background(), &librespot.NullLogger{}, client,
		func(context.Context) string { return strings.TrimPrefix(spServer.URL, "https://") },
		func(context.Context, bool) (string, error) { return "test-token", nil }, "test-device", "test-client-token")
	if err != nil {
		t.Fatal(err)
	}
	appEvents := &daemonRunEvents{readers: make(chan *audio.HttpChunkedReader, 1), primaryLoaded: make(chan struct{}, 1)}
	outputCreated := make(chan *daemonPassiveOutput, 1)
	playerInstance, err := player.NewPlayer(&player.Options{
		Log: &librespot.NullLogger{}, Spclient: sp, Events: appEvents,
		CountryCode: daemonString("US"),
		NewOutput: func(source librespot.Float32Reader, _ float32) (output.Output, error) {
			if gate != nil {
				gate.outputOnce.Do(func() {
					close(gate.entered)
					<-gate.release
				})
			}
			runOutput := &daemonPassiveOutput{
				reader: <-appEvents.readers,
				source: source,
				errCh:  make(chan error, 1),
			}
			outputCreated <- runOutput
			return runOutput, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dealerServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		<-r.Context().Done()
		_ = conn.CloseNow()
	}))
	t.Cleanup(dealerServer.Close)
	dealerClient := dealer.NewDealer(&librespot.NullLogger{}, dealerServer.Client(),
		func(context.Context) string { return strings.TrimPrefix(dealerServer.URL, "https://") },
		func(context.Context, bool) (string, error) { return "test-token", nil }, context.Background())
	accesspoint := ap.NewAccesspoint(&librespot.NullLogger{}, func(context.Context) string { return "127.0.0.1:1" }, "", context.Background())
	sess := &daemonRunSession{client: sp, dealer: dealerClient, ap: accesspoint, events: appEvents}

	playlistURI := "spotify:playlist:0000000000000000000000"
	trackA := &connectpb.ContextTrack{Uri: trackURI, Metadata: map[string]string{}}
	trackB := &connectpb.ContextTrack{Uri: trackURI, Metadata: map[string]string{}}
	trackList, err := tracks.NewTrackListFromContext(context.Background(), &librespot.NullLogger{}, sp, &connectpb.Context{
		Uri:      playlistURI,
		Metadata: map[string]string{"playlist_number_of_tracks": "2"},
		Pages:    []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{trackA, trackB}}},
	}, 2)
	if err != nil {
		t.Fatal(err)
	}
	trackList.GoStart(context.Background())
	trackList.AddToQueue(trackA)
	trackList.AddToQueue(trackB)
	trackList.SetPlayingQueue(true)

	timer := time.NewTimer(time.Hour)
	timer.Stop()
	timer.Reset(0)
	playerState := &connectpb.PlayerState{
		IsPlaying: true, Timestamp: time.Now().UnixMilli(),
		Track: trackList.CurrentTrack(), ContextUri: playlistURI,
		PlayOrigin: &connectpb.PlayOrigin{}, Suppressions: &connectpb.Suppressions{},
		Options: &connectpb.ContextPlayerOptions{},
	}
	appPlayer := &AppPlayer{
		app:  &App{log: &librespot.NullLogger{}, cfg: &Config{Bitrate: 160, VolumeSteps: 10, DeviceName: "test"}, client: client, server: noopApiServer{}, mpris: mpris.DummyServer{}},
		sess: sess, player: playerInstance, prodInfo: &ap.ProductInfo{},
		apReceive:     func(...ap.PacketType) <-chan ap.Packet { return make(chan ap.Packet) },
		prefetchTimer: timer, state: &State{device: &connectpb.DeviceInfo{}, player: playerState, tracks: trackList},
	}
	return appPlayer, targetRanges, rangeCanceled, outputCreated
}

func daemonString(value string) *string { return &value }

func mustOpenOgg(t *testing.T) io.Reader {
	t.Helper()
	data, err := os.ReadFile("../../vorbis/testdata/sine.ogg")
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(data)
}

func TestRunCloseCancelsLoadAndStalledPrefetchBeforeOutputShutdown(t *testing.T) {
	gate := &daemonOutputGate{entered: make(chan struct{}), release: make(chan struct{})}
	appPlayer, stalledRanges, canceledRanges, outputCreated := newDaemonRunFixture(t, gate)
	apiRecv := make(chan ApiRequest)
	apiDone := make(chan apiResponse, 1)
	go appPlayer.Run(context.Background(), apiRecv, nil)

	for range audio.PrefetchCount {
		select {
		case index := <-stalledRanges:
			if index == 0 {
				t.Fatalf("stalled range index = 0, want a later range")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("prefetch did not issue its later HTTP ranges")
		}
	}
	apiRecv <- ApiRequest{Type: ApiRequestTypeNext, Data: ApiRequestDataNext{}, resp: apiDone}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not enter loadCurrentTrack while promoting the prefetched stream")
	}
	closed := make(chan struct{})
	go func() {
		appPlayer.Close()
		close(closed)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		appPlayer.lifecycleMu.Lock()
		closing := appPlayer.closing
		appPlayer.lifecycleMu.Unlock()
		if closing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Close did not claim the Run lifecycle")
		}
		time.Sleep(time.Millisecond)
	}
	close(gate.release)
	select {
	case result := <-apiDone:
		if result.err != nil {
			t.Fatalf("next-track load failed: %v", result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not finish the in-flight track load after cancellation")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not wait for the Run owner to finish cleanup")
	}
	var outputClosed *daemonPassiveOutput
	select {
	case outputClosed = <-outputCreated:
	case <-time.After(2 * time.Second):
		t.Fatal("output was not closed during cleanup")
	}
	if !outputClosed.cancelled.Load() {
		t.Fatal("cleanup closed the output before canceling the stalled HTTP reader")
	}
	for range audio.PrefetchCount {
		select {
		case <-canceledRanges:
		case <-time.After(2 * time.Second):
			t.Fatal("cleanup waited for decoder shutdown before canceling a stalled range")
		}
	}
	if appPlayer.primaryStream != nil || appPlayer.secondaryStream != nil {
		t.Fatal("cleanup did not detach the owned streams")
	}
}

func TestRunCloseCancelsNextTrackLoadAfterNaturalEOF(t *testing.T) {
	gate := &daemonOutputGate{
		entered:               make(chan struct{}),
		release:               make(chan struct{}),
		stallSecondFirstRange: true,
		nextRangeStarted:      make(chan struct{}),
		nextRangeCanceled:     make(chan struct{}),
	}
	appPlayer, stalledRanges, _, outputCreated := newDaemonRunFixture(t, gate)
	apiRecv := make(chan ApiRequest)
	apiDone := make(chan apiResponse, 1)
	go appPlayer.Run(context.Background(), apiRecv, nil)

	for range audio.PrefetchCount {
		select {
		case index := <-stalledRanges:
			if index == 0 {
				t.Fatalf("stalled range index = 0, want a later range")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("prefetch did not issue its later HTTP ranges")
		}
	}
	apiRecv <- ApiRequest{Type: ApiRequestTypeNext, Data: ApiRequestDataNext{}, resp: apiDone}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not create the active output")
	}
	close(gate.release)
	select {
	case result := <-apiDone:
		if result.err != nil {
			t.Fatalf("initial track load failed: %v", result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not finish loading the initial track")
	}
	var activeOutput *daemonPassiveOutput
	select {
	case activeOutput = <-outputCreated:
	case <-time.After(2 * time.Second):
		t.Fatal("initial output was not created")
	}
	stream := appPlayer.primaryStream
	if stream == nil {
		t.Fatal("initial track stream is nil")
	}
	activeOutput.errCh <- &output.OutputError{
		Source:       stream.Source,
		StreamGen:    appPlayer.player.StreamGen(),
		CompletionID: 1,
		Err:          io.EOF,
	}
	select {
	case <-gate.nextRangeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("natural EOF did not start the next track's stalled HTTP request")
	}

	closed := make(chan struct{})
	go func() {
		appPlayer.Close()
		close(closed)
	}()
	select {
	case <-gate.nextRangeCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not cancel the next-track HTTP request promptly")
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not wait for the Run owner to finish")
	}
}

func TestDealerLogoutReturnsWhenRunIsCanceled(t *testing.T) {
	p := &AppPlayer{
		app:    &App{log: &librespot.NullLogger{}},
		sess:   &daemonRunSession{},
		logout: make(chan *AppPlayer),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- p.handleDealerMessage(ctx, dealer.Message{Uri: "hm://connect-state/v1/connect/logout"})
	}()
	select {
	case err := <-done:
		t.Fatalf("logout returned before cancellation with no receiver: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("logout handler returned error after cancellation: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("logout handler remained blocked after Run cancellation")
	}
}

func TestLogoutRequestDeliversWhenReceiverIsAvailable(t *testing.T) {
	p := &AppPlayer{logout: make(chan *AppPlayer)}
	received := make(chan *AppPlayer, 1)
	go func() { received <- <-p.logout }()
	if !p.requestLogout(context.Background()) {
		t.Fatal("logout request was not delivered")
	}
	select {
	case got := <-received:
		if got != p {
			t.Fatalf("received player %p, want %p", got, p)
		}
	case <-time.After(time.Second):
		t.Fatal("logout receiver did not get the request")
	}
}

func TestRunStartupFailureCleanupDoesNotWaitOnItself(t *testing.T) {
	appPlayer, _, _, _ := newDaemonRunFixture(t, nil)
	appPlayer.done = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	go appPlayer.Run(ctx, nil, nil)
	select {
	case <-appPlayer.done:
	case <-time.After(5 * time.Second):
		t.Fatal("failed Run startup did not complete cleanup")
	}
	appPlayer.Close()
}
