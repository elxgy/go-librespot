package spclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
)

type ContextResolver struct {
	log librespot.Logger

	sp *Spclient

	typ librespot.SpotifyIdType
	ctx *connectpb.Context
}

func isTracksComplete(ctx *connectpb.Context) bool {
	expectedNumberOfTracks := -1
	var err error = nil
	for key := range maps.Keys(ctx.Metadata) {
		if key == "playlist_number_of_tracks" {
			expectedNumberOfTracks, err = strconv.Atoi(ctx.Metadata[key])
			break
		}
	}

	// this method should not result in errors, it's just a "guess"
	if err != nil || expectedNumberOfTracks < 0 {
		return true
	}

	totalLength := 0
	for _, page := range ctx.Pages {
		totalLength += len(page.Tracks)
		if len(page.NextPageUrl) != 0 {
			return true
		}
	}

	return expectedNumberOfTracks == totalLength
}

func hasResolvablePages(ctx *connectpb.Context) bool {
	for _, page := range ctx.Pages {
		if len(page.Tracks) > 0 || len(page.PageUrl) > 0 || len(page.NextPageUrl) > 0 {
			return true
		}
	}

	return false
}

func isItemUri(uri string) bool {
	switch librespot.ContextUriType(uri) {
	case "track", "episode", "chapter":
		return !strings.HasPrefix(uri, "spotify:user:")
	}
	return false
}

func NewContextResolver(ctx context.Context, log librespot.Logger, sp *Spclient, spotCtx *connectpb.Context) (_ *ContextResolver, err error) {
	typ := librespot.InferSpotifyIdTypeFromContext(spotCtx)
	if typ == librespot.SpotifyIdTypeUnknown {
		return nil, fmt.Errorf("unsupported context type: %s", spotCtx.Uri)
	}

	if len(spotCtx.Pages) == 0 || !hasResolvablePages(spotCtx) || !isTracksComplete(spotCtx) {
		newSpotCtx, err := sp.ContextResolve(ctx, spotCtx.Uri)
		if err != nil {
			return nil, fmt.Errorf("failed resolving context %s: %w", spotCtx.Uri, err)
		} else if newSpotCtx.Loading {
			return nil, fmt.Errorf("context %s is loading", newSpotCtx.Uri)
		}

		if newSpotCtx.Metadata == nil {
			newSpotCtx.Metadata = map[string]string{}
		}
		maps.Copy(newSpotCtx.Metadata, spotCtx.Metadata)

		spotCtx = newSpotCtx
	}

	if !hasResolvablePages(spotCtx) {
		// Context resolve answers a bare track/episode/chapter URI with no pages.
		if !isItemUri(spotCtx.Uri) {
			return nil, fmt.Errorf("context %s has no tracks", spotCtx.Uri)
		}
		spotCtx.Pages = []*connectpb.ContextPage{{
			Tracks: []*connectpb.ContextTrack{{Uri: spotCtx.Uri, Metadata: map[string]string{}}},
		}}
	}

	autoplay := strings.HasPrefix(spotCtx.Uri, "spotify:station:")
	for _, page := range spotCtx.Pages {
		for _, track := range page.Tracks {
			if autoplay {
				if track.Metadata == nil {
					track.Metadata = map[string]string{}
				}
				track.Metadata["autoplay.is_autoplay"] = "true"
			}
		}
	}

	return &ContextResolver{log, sp, typ, spotCtx}, nil
}

func (r *ContextResolver) Type() librespot.SpotifyIdType {
	return r.typ
}

func (r *ContextResolver) Uri() string {
	return r.ctx.Uri
}

func (r *ContextResolver) Metadata() map[string]string {
	return r.ctx.Metadata
}

func (r *ContextResolver) Restrictions() *connectpb.Restrictions {
	return r.ctx.Restrictions
}

func (r *ContextResolver) loadPage(ctx context.Context, url string) (*connectpb.ContextPage, error) {
	if !strings.HasPrefix(url, "hm://") {
		return nil, fmt.Errorf("invalid page url: %s", url)
	}

	r.log.WithField("uri", r.Uri()).Tracef("loading context page from %s", url)

	if IsPlaylistPageUrl(url) {
		page, err := r.sp.PlaylistPage(ctx, url)
		if err != nil {
			return nil, fmt.Errorf("failed requesting page at %s: %w", url, err)
		}
		return page, nil
	}

	resp, err := r.sp.RequestHm(ctx, "GET", url, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("failed requesting page at %s: %w", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("invalid status code from page at %s: %d", url, resp.StatusCode)
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading page response body: %w", err)
	}

	var contextPage connectpb.ContextPage
	if err := json.Unmarshal(respBytes, &contextPage); err != nil {
		return nil, fmt.Errorf("failed json unmarshalling ContextPage: %w", err)
	}

	r.log.WithField("uri", r.Uri()).
		Tracef("fetched new page from %s (has next: %t)", contextPage.PageUrl, len(contextPage.NextPageUrl) > 0)

	return &contextPage, nil
}

// PageFetch is an immutable snapshot of the next context-page request.
type PageFetch struct {
	owner *ContextResolver
	index int
	url   string
	page  *connectpb.ContextPage
}

func (f PageFetch) Index() int  { return f.index }
func (f PageFetch) URL() string { return f.url }

type PageResult struct {
	request PageFetch
	page    *connectpb.ContextPage
}

func (r *ContextResolver) NextPageFetch(idx int) (PageFetch, error) {
	if idx < 0 || idx > len(r.ctx.Pages) {
		return PageFetch{}, fmt.Errorf("invalid page index %d", idx)
	}
	if idx < len(r.ctx.Pages) {
		page := r.ctx.Pages[idx]
		if len(page.Tracks) > 0 {
			return PageFetch{owner: r, index: idx, page: proto.Clone(page).(*connectpb.ContextPage)}, nil
		}
		if page.PageUrl == "" {
			return PageFetch{}, fmt.Errorf("invalid empty page without url")
		}
		return PageFetch{owner: r, index: idx, url: page.PageUrl}, nil
	}
	if idx == 0 || r.ctx.Pages[idx-1].NextPageUrl == "" {
		return PageFetch{}, io.EOF
	}
	return PageFetch{owner: r, index: idx, url: r.ctx.Pages[idx-1].NextPageUrl}, nil
}

func (r *ContextResolver) FetchPage(ctx context.Context, req PageFetch) (PageResult, error) {
	if req.owner != r {
		return PageResult{}, fmt.Errorf("page fetch belongs to another resolver")
	}
	page := req.page
	if page == nil {
		var err error
		page, err = r.loadPage(ctx, req.url)
		if err != nil {
			return PageResult{}, err
		}
	}
	return PageResult{request: req, page: proto.Clone(page).(*connectpb.ContextPage)}, nil
}

func (r *ContextResolver) MatchesPageFetch(req PageFetch) bool {
	if req.owner != r || req.index < 0 || req.index > len(r.ctx.Pages) {
		return false
	}
	if req.index < len(r.ctx.Pages) {
		page := r.ctx.Pages[req.index]
		if len(page.Tracks) > 0 {
			return req.page != nil && req.url == ""
		}
		return req.page == nil && page.PageUrl != "" && req.url == page.PageUrl
	}
	return req.page == nil && req.index > 0 && req.url != "" && req.url == r.ctx.Pages[req.index-1].NextPageUrl
}

func (r *ContextResolver) ApplyPage(result PageResult) ([]*connectpb.ContextTrack, error) {
	req := result.request
	if req.owner != r || !r.MatchesPageFetch(req) {
		return nil, fmt.Errorf("stale context page result")
	}
	if result.page == nil || len(result.page.Tracks) == 0 {
		return nil, fmt.Errorf("loaded an empty context page")
	}
	page := proto.Clone(result.page).(*connectpb.ContextPage)
	if result.request.index == len(r.ctx.Pages) {
		r.ctx.Pages = append(r.ctx.Pages, page)
	} else {
		r.ctx.Pages[result.request.index] = page
	}
	return page.Tracks, nil
}

func (r *ContextResolver) Page(ctx context.Context, idx int) ([]*connectpb.ContextTrack, error) {
	for i := len(r.ctx.Pages); i < idx; i++ {
		if _, err := r.Page(ctx, i); err != nil {
			return nil, err
		}
	}
	req, err := r.NextPageFetch(idx)
	if err != nil {
		return nil, err
	}
	result, err := r.FetchPage(ctx, req)
	if err != nil {
		return nil, err
	}
	return r.ApplyPage(result)
}
