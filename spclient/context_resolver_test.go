//go:build test_unit

package spclient

import (
	"context"
	"io"
	"testing"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/stretchr/testify/require"
)

func TestNewContextResolverBareUris(t *testing.T) {
	spotCtx := &connectpb.Context{Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{
		{Uri: "spotify:track:1BdI8NEvZx61tnkbuAxC5x"},
		{Uri: "spotify:track:4u615SPuJfGtPaEUSKwuK4"},
	}}}}

	r, err := NewContextResolver(context.Background(), &librespot.NullLogger{}, nil, spotCtx)
	require.NoError(t, err)
	require.Equal(t, librespot.SpotifyIdTypeTrack, r.Type())
	require.Empty(t, r.Uri())

	_, err = NewContextResolver(context.Background(), &librespot.NullLogger{}, nil, &connectpb.Context{})
	require.Error(t, err)
}

func TestNewContextResolverWebApiUris(t *testing.T) {
	for _, uri := range []string{librespot.WebApiTrackListUri, librespot.WebApiTrackListUri + ":2rTTCnsdFHFb5KvCEsY2lb"} {
		spotCtx := &connectpb.Context{Uri: uri, Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{
			{Uri: "spotify:track:1BdI8NEvZx61tnkbuAxC5x"},
			{Uri: "spotify:track:4u615SPuJfGtPaEUSKwuK4"},
		}}}}

		r, err := NewContextResolver(context.Background(), &librespot.NullLogger{}, nil, spotCtx)
		require.NoError(t, err, uri)
		require.Equal(t, librespot.SpotifyIdTypeTrack, r.Type(), uri)
		require.Equal(t, uri, r.Uri())
	}
}

func TestHasResolvablePages(t *testing.T) {
	tests := []struct {
		name string
		ctx  *connectpb.Context
		want bool
	}{
		{
			name: "no pages",
			ctx:  &connectpb.Context{},
			want: false,
		},
		{
			name: "skeleton page",
			ctx: &connectpb.Context{
				Pages: []*connectpb.ContextPage{{}},
			},
			want: false,
		},
		{
			name: "page with tracks",
			ctx: &connectpb.Context{
				Pages: []*connectpb.ContextPage{{
					Tracks: []*connectpb.ContextTrack{{Uri: "spotify:track:2FY7b99s15jUprqC0M5NCT"}},
				}},
			},
			want: true,
		},
		{
			name: "empty page with PageUrl",
			ctx: &connectpb.Context{
				Pages: []*connectpb.ContextPage{{PageUrl: "hm://something/page"}},
			},
			want: true,
		},
		{
			name: "empty page with NextPageUrl",
			ctx: &connectpb.Context{
				Pages: []*connectpb.ContextPage{{NextPageUrl: "hm://something/next"}},
			},
			want: true,
		},
		{
			name: "one skeleton page among usable ones",
			ctx: &connectpb.Context{
				Pages: []*connectpb.ContextPage{
					{},
					{Tracks: []*connectpb.ContextTrack{{Uri: "spotify:track:2FY7b99s15jUprqC0M5NCT"}}},
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasResolvablePages(tt.ctx); got != tt.want {
				t.Errorf("hasResolvablePages() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestContextResolverWithoutPages(t *testing.T) {
	r := &ContextResolver{log: &librespot.NullLogger{}, typ: librespot.SpotifyIdTypeTrack, ctx: &connectpb.Context{Uri: "spotify:track:197PHOBtgwBTSky9oye0u9"}}
	_, err := r.Page(context.Background(), 0)
	require.ErrorIs(t, err, io.EOF)

	for _, uri := range []string{"spotify:track:197PHOBtgwBTSky9oye0u9", "spotify:episode:512ojhOuo1ktJprKbVcKyQ"} {
		require.True(t, isItemUri(uri), uri)
	}
	for _, uri := range []string{"spotify:album:2up3OPMp9Tb4dAKM2erWXQ", "spotify:user:someone:collection", "spotify:show:5CfCWKI5pZ28U0uOzXkDHe"} {
		require.False(t, isItemUri(uri), uri)
	}
}
