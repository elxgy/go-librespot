//go:build test_unit

package tracks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/elxgy/go-librespot/spclient"
)

func newDetachedPageList(t *testing.T) *List {
	t.Helper()
	ctx := &connectpb.Context{Uri: "spotify:playlist:test", Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{{Uri: "spotify:track:0000000000000000000000"}}}}}
	list, err := NewTrackListFromContext(context.Background(), &librespot.NullLogger{}, nil, ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestDetachedPageRejectsDuplicateAndOtherList(t *testing.T) {
	list := newDetachedPageList(t)
	other := newDetachedPageList(t)
	fetch, err := list.NextPageFetch()
	if err != nil {
		t.Fatal(err)
	}
	result, err := fetch.FetchPage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if list.tracks.len() != 0 {
		t.Fatal("fetch mutated list")
	}
	if err = other.ApplyPage(result); err == nil {
		t.Fatal("other list accepted result")
	}
	if err = list.ApplyPage(result); err != nil {
		t.Fatal(err)
	}
	if err = list.ApplyPage(result); err == nil {
		t.Fatal("duplicate result accepted")
	}
	if _, err = list.NextPageFetch(); !errors.Is(err, io.EOF) {
		t.Fatalf("got %v, want EOF", err)
	}
}

func TestDetachedPageRejectsResultAfterReset(t *testing.T) {
	list := newDetachedPageList(t)
	fetch, err := list.NextPageFetch()
	if err != nil {
		t.Fatal(err)
	}
	result, err := fetch.FetchPage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	list.tracks.clear()
	if err = list.ApplyPage(result); err == nil {
		t.Fatal("reset list accepted old result")
	}
}

func TestDetachedPageDoesNotMarkRemainingPagesComplete(t *testing.T) {
	ctx := &connectpb.Context{Uri: "spotify:playlist:test", Pages: []*connectpb.ContextPage{
		{Tracks: []*connectpb.ContextTrack{{Uri: "spotify:track:0000000000000000000000"}}},
		{Tracks: []*connectpb.ContextTrack{{Uri: "spotify:track:1111111111111111111111"}}},
	}}
	list, err := NewTrackListFromContext(context.Background(), &librespot.NullLogger{}, nil, ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	fetch, err := list.NextPageFetch()
	if err != nil {
		t.Fatal(err)
	}
	result, err := fetch.FetchPage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err = list.ApplyPage(result); err != nil {
		t.Fatal(err)
	}
	if got := len(list.AllTracks(context.Background())); got != 2 {
		t.Fatalf("loaded %d tracks, want 2", got)
	}
}

func newTestSpclient(t *testing.T, server *httptest.Server) *spclient.Spclient {
	t.Helper()
	sp, err := spclient.NewSpclient(
		context.Background(),
		&librespot.NullLogger{},
		server.Client(),
		func(context.Context) string { return server.Listener.Addr().String() },
		func(context.Context, bool) (string, error) { return "test-access-token", nil },
		"test-device",
		"test-client-token",
	)
	if err != nil {
		t.Fatal(err)
	}
	return sp
}

func writeJSONPage(w http.ResponseWriter, page *connectpb.ContextPage) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(page)
}

func TestDelayedHTTPPageFetchRacingContextReplacement(t *testing.T) {
	const (
		trackA0 = "spotify:track:0000000000000000000000"
		trackA1 = "spotify:track:1111111111111111111111"
		trackB0 = "spotify:track:2222222222222222222222"
		trackB1 = "spotify:track:3333333333333333333333"
	)
	pageA1Started := make(chan struct{})
	releaseA1 := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page/a1":
			close(pageA1Started)
			select {
			case <-releaseA1:
			case <-r.Context().Done():
				return
			}
			writeJSONPage(w, &connectpb.ContextPage{
				PageUrl: "hm://page/a1",
				Tracks:  []*connectpb.ContextTrack{{Uri: trackA1}},
			})
		case "/page/b1":
			writeJSONPage(w, &connectpb.ContextPage{
				PageUrl: "hm://page/b1",
				Tracks:  []*connectpb.ContextTrack{{Uri: trackB1}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	sp := newTestSpclient(t, server)
	ctx := context.Background()

	listA, err := NewTrackListFromContext(ctx, &librespot.NullLogger{}, sp, &connectpb.Context{
		Uri: "spotify:playlist:alpha",
		Pages: []*connectpb.ContextPage{{
			NextPageUrl: "hm://page/a1",
			Tracks:      []*connectpb.ContextTrack{{Uri: trackA0}},
		}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	fetchA0, err := listA.NextPageFetch()
	if err != nil {
		t.Fatal(err)
	}
	resA0, err := fetchA0.FetchPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := listA.ApplyPage(resA0); err != nil {
		t.Fatal(err)
	}
	if !listA.GoNext(ctx) {
		t.Fatal("failed advancing listA to track 0")
	}

	fetchA1, err := listA.NextPageFetch()
	if err != nil {
		t.Fatal(err)
	}
	if fetchA1.Index() != 1 || fetchA1.URL() != "hm://page/a1" {
		t.Fatalf("unexpected fetchA1: index=%d url=%q", fetchA1.Index(), fetchA1.URL())
	}

	type fetchOut struct {
		res PageResult
		err error
	}
	delayed := make(chan fetchOut, 1)
	go func() {
		res, err := fetchA1.FetchPage(ctx)
		delayed <- fetchOut{res: res, err: err}
	}()

	select {
	case <-pageA1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("delayed page fetch did not hit HTTP server")
	}

	// Replace active context while page A1 is still in flight.
	active, err := NewTrackListFromContext(ctx, &librespot.NullLogger{}, sp, &connectpb.Context{
		Uri: "spotify:playlist:beta",
		Pages: []*connectpb.ContextPage{{
			NextPageUrl: "hm://page/b1",
			Tracks:      []*connectpb.ContextTrack{{Uri: trackB0}},
		}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	fetchB0, err := active.NextPageFetch()
	if err != nil {
		t.Fatal(err)
	}
	resB0, err := fetchB0.FetchPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := active.ApplyPage(resB0); err != nil {
		t.Fatal(err)
	}
	if !active.GoNext(ctx) {
		t.Fatal("failed advancing active list to track B0")
	}

	// Release delayed HTTP response from old context.
	close(releaseA1)
	var stale fetchOut
	select {
	case stale = <-delayed:
	case <-time.After(2 * time.Second):
		t.Fatal("delayed page fetch did not finish")
	}
	if stale.err != nil {
		t.Fatalf("delayed HTTP fetch failed: %v", stale.err)
	}

	if err := active.ApplyPage(stale.res); err == nil {
		t.Fatal("active context accepted stale page from replaced context")
	}
	if got := active.CurrentTrack(); got == nil || got.Uri != trackB0 {
		t.Fatalf("current track = %v, want %s", got, trackB0)
	}
	if got := active.UpcomingTracksLoaded(10); len(got) != 0 {
		t.Fatalf("unexpected upcoming loaded tracks: %v", got)
	}
	if got := active.NextTracksLoaded(nil); len(got) != 0 {
		t.Fatalf("unexpected next loaded tracks: %v", got)
	}
	if got := active.PeekNextLoaded(); got != nil {
		t.Fatalf("unexpected peek next loaded: %v", got)
	}

	// Active context can still fetch and apply its own next page cleanly.
	fetchB1, err := active.NextPageFetch()
	if err != nil {
		t.Fatal(err)
	}
	resB1, err := fetchB1.FetchPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := active.ApplyPage(resB1); err != nil {
		t.Fatal(err)
	}
	if got := active.UpcomingTracksLoaded(10); len(got) != 1 || got[0].Uri != trackB1 {
		t.Fatalf("upcoming loaded = %v, want [%s]", got, trackB1)
	}
	if got := active.NextTracksLoaded(nil); len(got) != 1 || got[0].Uri != trackB1 {
		t.Fatalf("next loaded = %v, want [%s]", got, trackB1)
	}
	if got := active.PeekNextLoaded(); got == nil || got.Uri != trackB1 {
		t.Fatalf("peek next loaded = %v, want %s", got, trackB1)
	}
}

func TestDelayedHTTPPageFetchRacingListReset(t *testing.T) {
	const (
		trackA0 = "spotify:track:0000000000000000000000"
		trackA1 = "spotify:track:1111111111111111111111"
	)
	pageStarted := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/page/a1" {
			http.NotFound(w, r)
			return
		}
		close(pageStarted)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		writeJSONPage(w, &connectpb.ContextPage{
			PageUrl: "hm://page/a1",
			Tracks:  []*connectpb.ContextTrack{{Uri: trackA1}},
		})
	}))
	defer server.Close()

	sp := newTestSpclient(t, server)
	ctx := context.Background()

	list, err := NewTrackListFromContext(ctx, &librespot.NullLogger{}, sp, &connectpb.Context{
		Uri: "spotify:playlist:alpha",
		Pages: []*connectpb.ContextPage{{
			NextPageUrl: "hm://page/a1",
			Tracks:      []*connectpb.ContextTrack{{Uri: trackA0}},
		}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	fetch0, err := list.NextPageFetch()
	if err != nil {
		t.Fatal(err)
	}
	res0, err := fetch0.FetchPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := list.ApplyPage(res0); err != nil {
		t.Fatal(err)
	}
	if !list.GoNext(ctx) {
		t.Fatal("failed advancing list")
	}

	fetch1, err := list.NextPageFetch()
	if err != nil {
		t.Fatal(err)
	}
	type fetchOut struct {
		res PageResult
		err error
	}
	delayed := make(chan fetchOut, 1)
	go func() {
		res, err := fetch1.FetchPage(ctx)
		delayed <- fetchOut{res: res, err: err}
	}()

	select {
	case <-pageStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("delayed page fetch did not start")
	}

	// Reset the list while HTTP fetch is in flight.
	list.tracks.clear()
	list.playbackOrder = nil
	list.dropped = nil
	list.playbackPos = -1

	close(release)
	var stale fetchOut
	select {
	case stale = <-delayed:
	case <-time.After(2 * time.Second):
		t.Fatal("delayed page fetch did not finish")
	}
	if stale.err != nil {
		t.Fatalf("delayed HTTP fetch failed: %v", stale.err)
	}

	if err := list.ApplyPage(stale.res); err == nil {
		t.Fatal("reset list accepted delayed page")
	}
	if got := list.CurrentTrack(); got != nil {
		t.Fatalf("reset list has current track %v", got)
	}
	if got := list.UpcomingTracksLoaded(10); len(got) != 0 {
		t.Fatalf("reset list has upcoming tracks %v", got)
	}
	if got := list.NextTracksLoaded(nil); len(got) != 0 {
		t.Fatalf("reset list has next tracks %v", got)
	}
	if got := list.PeekNextLoaded(); got != nil {
		t.Fatalf("reset list has peek next %v", got)
	}
}
