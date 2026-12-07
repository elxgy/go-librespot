//go:build test_unit

package tracks

import (
	"context"
	"errors"
	"io"
	"testing"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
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
