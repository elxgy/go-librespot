//go:build test_unit

package tracks

import (
	"context"
	"testing"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// The List is used with a mock page resolver so that any unexpected Page()
// call (i.e. a fetch triggered by the loaded-only read methods) panics the
// mock. The single expected Page(0) covers the setup fetch.
func newTestLoadedList(t *testing.T, uris []string) (*List, *librespot.MockPageResolver[*connectpb.ContextTrack]) {
	t.Helper()

	spotCtx := &connectpb.Context{
		Uri: "spotify:playlist:test",
		Pages: []*connectpb.ContextPage{
			{Tracks: []*connectpb.ContextTrack{{Uri: "spotify:track:0000000000000000000000"}}},
		},
	}
	tl, err := NewTrackListFromContext(context.Background(), &librespot.NullLogger{}, nil, spotCtx, 0)
	if err != nil {
		t.Fatalf("failed building track list: %v", err)
	}

	resolver := librespot.NewMockPageResolver[*connectpb.ContextTrack](t)
	var page []*connectpb.ContextTrack
	for _, uri := range uris {
		page = append(page, &connectpb.ContextTrack{Uri: uri})
	}
	resolver.EXPECT().Page(mock.Anything, 0).Return(page, nil).Once()
	tl.tracks = newPagedList[*connectpb.ContextTrack](tl.log, resolver)
	if _, err := tl.tracks.fetchNextPage(context.Background()); err != nil {
		t.Fatalf("failed loading page: %v", err)
	}

	tl.playbackPos = -1
	tl.buildPlaybackOrder()
	return tl, resolver
}

func TestUpcomingTracksLoadedDoesNotFetch(t *testing.T) {
	uris := []string{"spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222", "spotify:track:3333333333333333333333"}
	tl, _ := newTestLoadedList(t, uris)

	if err := tl.Seek(context.Background(), func(track *connectpb.ContextTrack) bool { return track.Uri == uris[0] }); err != nil {
		t.Fatalf("seek failed: %v", err)
	}

	got := tl.UpcomingTracksLoaded(2)
	assert.Len(t, got, 2)
	assert.Equal(t, uris[1], got[0].Uri)
	assert.Equal(t, uris[2], got[1].Uri)

	got = tl.UpcomingTracksLoaded(5)
	assert.Len(t, got, 2, "must stop at the loaded boundary")
}

func TestNextTracksLoadedDoesNotFetch(t *testing.T) {
	uris := []string{"spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222"}
	tl, _ := newTestLoadedList(t, uris)

	if err := tl.Seek(context.Background(), func(track *connectpb.ContextTrack) bool { return track.Uri == uris[0] }); err != nil {
		t.Fatalf("seek failed: %v", err)
	}

	got := tl.NextTracksLoaded(nil)
	assert.Len(t, got, 1)
	assert.Equal(t, uris[1], got[0].Uri)
}

func TestNextTracksLoadedWithHint(t *testing.T) {
	uris := []string{"spotify:track:1111111111111111111111"}
	tl, _ := newTestLoadedList(t, uris)

	if err := tl.Seek(context.Background(), func(track *connectpb.ContextTrack) bool { return track.Uri == uris[0] }); err != nil {
		t.Fatalf("seek failed: %v", err)
	}

	hint := []*connectpb.ContextTrack{{Uri: "spotify:track:4444444444444444444444"}}
	got := tl.NextTracksLoaded(hint)
	assert.Len(t, got, 1)
	assert.Equal(t, hint[0].Uri, got[0].Uri)
}

func TestUpcomingTracksLoadedWithQueue(t *testing.T) {
	uris := []string{"spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222"}
	tl, _ := newTestLoadedList(t, uris)

	if err := tl.Seek(context.Background(), func(track *connectpb.ContextTrack) bool { return track.Uri == uris[0] }); err != nil {
		t.Fatalf("seek failed: %v", err)
	}

	tl.AddToQueue(&connectpb.ContextTrack{Uri: "spotify:track:5555555555555555555555", Metadata: map[string]string{}})

	got := tl.UpcomingTracksLoaded(10)
	assert.Len(t, got, 2)
	assert.Equal(t, "spotify:track:5555555555555555555555", got[0].Uri)
	assert.Equal(t, uris[1], got[1].Uri)
}

func TestQueuedPlaybackBeforeContextStart(t *testing.T) {
	ctx := context.Background()
	uris := []string{"spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222", "spotify:track:3333333333333333333333"}
	queued := "spotify:track:5555555555555555555555"
	newList := func(t *testing.T) *List {
		tl, _ := newTestLoadedList(t, uris)
		if !tl.GoBeforeStart(ctx) {
			t.Fatal("could not position before context")
		}
		tl.AddToQueue(&connectpb.ContextTrack{Uri: queued})
		tl.SetPlayingQueue(true)
		return tl
	}
	toURIs := func(items []*connectpb.ProvidedTrack) []string {
		out := make([]string, 0, len(items))
		for _, item := range items {
			out = append(out, item.Uri)
		}
		return out
	}
	t.Run("upcoming and next", func(t *testing.T) {
		tl := newList(t)
		assert.Equal(t, queued, tl.CurrentTrack().Uri)
		assert.Equal(t, uris, toURIs(tl.UpcomingTracksLoaded(10)))
		assert.Equal(t, uris, toURIs(tl.NextTracksLoaded(nil)))
		assert.Equal(t, uris, toURIs(tl.UpcomingTracks(ctx, 10)))
		assert.Equal(t, uris, toURIs(tl.NextTracks(ctx, nil)))
		assert.Equal(t, uris[0], tl.PeekNextLoaded().Uri)
		assert.Equal(t, uris[0], tl.PeekNext(ctx).Uri)
		assert.Empty(t, tl.PrevTracks())
		assert.True(t, tl.GoNext(ctx))
		assert.Equal(t, uris[0], tl.CurrentTrack().Uri)
		assert.False(t, tl.playingQueue)
	})
	t.Run("previous", func(t *testing.T) {
		tl := newList(t)
		assert.False(t, tl.GoPrev())
		assert.True(t, tl.playingQueue)
		if assert.NotNil(t, tl.CurrentTrack()) {
			assert.Equal(t, queued, tl.CurrentTrack().Uri)
		}
		assert.Equal(t, uris, toURIs(tl.UpcomingTracksLoaded(10)))
	})
	t.Run("before start without queue", func(t *testing.T) {
		tl, _ := newTestLoadedList(t, uris)
		assert.True(t, tl.GoBeforeStart(ctx))
		assert.Empty(t, tl.UpcomingTracksLoaded(10))
	})
	t.Run("shuffle", func(t *testing.T) {
		tl := newList(t)
		assert.NoError(t, tl.ToggleShuffle(ctx, true))
		assert.Equal(t, -1, tl.ShuffleStartPos())
		assert.ElementsMatch(t, uris, toURIs(tl.UpcomingTracksLoaded(10)))
	})
	t.Run("edit", func(t *testing.T) {
		tl := newList(t)
		assert.True(t, tl.ReorderUpNext(0, 2))
		assert.Equal(t, []string{uris[1], uris[2], uris[0]}, toURIs(tl.UpcomingTracksLoaded(10)))
		assert.True(t, tl.RemoveUpNext(1))
		assert.Equal(t, []string{uris[1], uris[0]}, toURIs(tl.UpcomingTracksLoaded(10)))
	})
}
