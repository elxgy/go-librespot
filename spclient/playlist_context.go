package spclient

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	playlist4pb "github.com/elxgy/go-librespot/proto/spotify/playlist4"
	"google.golang.org/protobuf/proto"
)

const playlistPageSize = 50

const playlistPageUrlPrefix = "hm://playlist/v2/playlist/"

func playlistPageUrl(playlist librespot.SpotifyId, from int) string {
	return fmt.Sprintf("%s%s?from=%d&length=%d", playlistPageUrlPrefix, playlist.Base62(), from, playlistPageSize)
}

// IsPlaylistPageUrl reports whether a context page URL points to a playlist
// service page to be loaded with PlaylistPage.
func IsPlaylistPageUrl(url string) bool {
	return strings.HasPrefix(url, playlistPageUrlPrefix)
}

// PlaylistContext builds a playlist context from the playlist service so mixed
// track and episode playlists retain all items, fetching only the first page
// up front and chaining later pages through NextPageUrl.
func (c *Spclient) PlaylistContext(ctx context.Context, playlist librespot.SpotifyId) (*connectpb.Context, error) {
	list, err := c.playlist(ctx, playlistPageUrl(playlist, 0))
	if err != nil {
		return nil, err
	}

	return &connectpb.Context{
		Uri:      playlist.Uri(),
		Url:      "context://" + playlist.Uri(),
		Metadata: playlistMetadata(list),
		Pages:    []*connectpb.ContextPage{playlistContextPage(playlist, list)},
	}, nil
}

// PlaylistPage loads a subsequent page of a playlist context.
func (c *Spclient) PlaylistPage(ctx context.Context, pageUrl string) (*connectpb.ContextPage, error) {
	base62, _, _ := strings.Cut(strings.TrimPrefix(pageUrl, playlistPageUrlPrefix), "?")
	playlist, err := librespot.SpotifyIdFromBase62(librespot.SpotifyIdTypePlaylist, base62)
	if err != nil {
		return nil, fmt.Errorf("invalid playlist page url %s: %w", pageUrl, err)
	}

	list, err := c.playlist(ctx, pageUrl)
	if err != nil {
		return nil, err
	}

	return playlistContextPage(*playlist, list), nil
}

func (c *Spclient) playlist(ctx context.Context, pageUrl string) (*playlist4pb.SelectedListContent, error) {
	resp, err := c.RequestHm(ctx, "GET", pageUrl, nil, nil)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("invalid status code from playlist: %d", resp.StatusCode)
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading response body: %w", err)
	}

	var list playlist4pb.SelectedListContent
	if err := proto.Unmarshal(respBytes, &list); err != nil {
		return nil, fmt.Errorf("failed unmarshalling SelectedListContent: %w", err)
	}

	return &list, nil
}

func playlistMetadata(list *playlist4pb.SelectedListContent) map[string]string {
	attrs := list.GetAttributes()

	metadata := map[string]string{
		"context_description": attrs.GetName(),
		"context_owner":       list.GetOwnerUsername(),
		"playlist.revision":   hex.EncodeToString(list.GetRevision()),
	}
	if attrs.GetDescription() != "" {
		metadata["context_long_description"] = attrs.GetName()
	}
	if format := attrs.GetFormat(); format != "" {
		metadata["format_list_type"] = format
	}
	// Format attributes follow and override image_url for editorial playlists.
	if picture := attrs.GetPicture(); len(picture) > 0 {
		metadata["image_url"] = "https://u.scdn.co/images/pl/default/" + hex.EncodeToString(picture)
	}
	for _, attr := range attrs.GetFormatAttributes() {
		metadata[attr.GetKey()] = attr.GetValue()
	}

	return metadata
}

func playlistContextPage(playlist librespot.SpotifyId, list *playlist4pb.SelectedListContent) *connectpb.ContextPage {
	owner := list.GetOwnerUsername()
	items := list.GetContents().GetItems()

	tracks := make([]*connectpb.ContextTrack, 0, len(items))
	for _, item := range items {
		attrs := item.GetAttributes()
		uid := hex.EncodeToString(attrs.GetItemId())

		addedBy := attrs.GetAddedBy()
		if addedBy == "" {
			addedBy = owner
		}

		metadata := map[string]string{
			"added_by_username": addedBy,
			"highlight_id":      uid,
		}
		if attrs != nil && attrs.Timestamp != nil {
			metadata["added_at"] = strconv.FormatInt(attrs.GetTimestamp(), 10)
		}
		for _, attr := range attrs.GetFormatAttributes() {
			metadata[attr.GetKey()] = attr.GetValue()
		}

		tracks = append(tracks, &connectpb.ContextTrack{
			Uri:      item.GetUri(),
			Uid:      uid,
			Metadata: metadata,
		})
	}

	page := &connectpb.ContextPage{Tracks: tracks}
	if list.GetContents().GetTruncated() && len(items) > 0 {
		page.NextPageUrl = playlistPageUrl(playlist, int(list.GetContents().GetPos())+len(items))
	}
	return page
}
