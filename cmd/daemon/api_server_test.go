//go:build test_unit

package main

import (
	"bytes"
	"testing"

	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/ap"
	metadatapb "github.com/elxgy/go-librespot/proto/spotify/metadata"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func testGid(b byte) []byte {
	return bytes.Repeat([]byte{b}, 16)
}

func TestApiResponseStatusTrackToleratesIncompleteMetadata(t *testing.T) {
	p := &AppPlayer{
		app:      &App{cfg: &Config{}},
		prodInfo: &ap.ProductInfo{},
	}

	incompleteTrack := &metadatapb.Track{
		Name:   proto.String("Track"),
		Artist: []*metadatapb.Artist{{Gid: testGid(0xa2)}},
	}
	track := p.newApiResponseStatusTrack(librespot.NewMediaFromTrack(incompleteTrack), 1234)
	require.Equal(t, "Track", track.Name)
	require.Equal(t, "", track.Uri)
	require.Equal(t, "", track.AlbumName)
	require.Equal(t, "", track.ReleaseDate)
	require.Equal(t, []string{""}, track.ArtistNames)
	require.Equal(t, int64(1234), track.Position)
	require.Equal(t, 0, track.Duration)
	require.Equal(t, 0, track.TrackNumber)
	require.Equal(t, 0, track.DiscNumber)
	require.Nil(t, track.AlbumCoverUrl)

	alone := &metadatapb.Track{
		Gid:  testGid(0x02),
		Name: proto.String("Alone"),
	}
	aloneTrack := p.newApiResponseStatusTrack(librespot.NewMediaFromTrack(alone), 0)
	require.Equal(t, librespot.SpotifyIdFromGid(librespot.SpotifyIdTypeTrack, testGid(0x02)).Uri(), aloneTrack.Uri)
	require.Equal(t, []string{}, aloneTrack.ArtistNames)

	incompleteEpisode := &metadatapb.Episode{
		Name: proto.String("Episode"),
	}
	episode := p.newApiResponseStatusTrack(librespot.NewMediaFromEpisode(incompleteEpisode), 500)
	require.Equal(t, "Episode", episode.Name)
	require.Equal(t, "", episode.Uri)
	require.Equal(t, "", episode.AlbumName)
	require.Equal(t, []string{}, episode.ArtistNames)
	require.Equal(t, int64(500), episode.Position)
	require.Equal(t, 0, episode.Duration)
	require.Nil(t, episode.AlbumCoverUrl)

	namelessShowEpisode := &metadatapb.Episode{
		Gid:  testGid(0x05),
		Name: proto.String("Episode With Unnamed Show"),
		Show: &metadatapb.Show{Gid: testGid(0x04)},
	}
	nameless := p.newApiResponseStatusTrack(librespot.NewMediaFromEpisode(namelessShowEpisode), 0)
	require.Equal(t, librespot.SpotifyIdFromGid(librespot.SpotifyIdTypeEpisode, testGid(0x05)).Uri(), nameless.Uri)
	require.Equal(t, []string{}, nameless.ArtistNames)
	require.Equal(t, "", nameless.AlbumName)

	nilProdInfo := &AppPlayer{app: &App{cfg: &Config{}}}
	require.NotPanics(t, func() {
		got := nilProdInfo.newApiResponseStatusTrack(librespot.NewMediaFromTrack(&metadatapb.Track{}), 0)
		require.Nil(t, got.AlbumCoverUrl)
		require.Equal(t, []string{}, got.ArtistNames)
	})
}

func TestGidUriToleratesMalformedGids(t *testing.T) {
	require.Equal(t, "", gidUri(librespot.SpotifyIdTypeAlbum, nil))
	require.Equal(t, "", gidUri(librespot.SpotifyIdTypeAlbum, []byte{1, 2, 3}))
	valid := testGid(0x11)
	require.Equal(t, librespot.SpotifyIdFromGid(librespot.SpotifyIdTypeTrack, valid).Uri(), gidUri(librespot.SpotifyIdTypeTrack, valid))
}

func TestReleaseDateNilSafe(t *testing.T) {
	require.Equal(t, "", releaseDate(nil))
	year := int32(2026)
	require.NotEmpty(t, releaseDate(&metadatapb.Date{Year: &year}))
}
