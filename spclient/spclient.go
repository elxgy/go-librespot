package spclient

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	storagepb "github.com/elxgy/go-librespot/proto/spotify/download"
	eventsenderpb "github.com/elxgy/go-librespot/proto/spotify/event_sender"
	extmetadatapb "github.com/elxgy/go-librespot/proto/spotify/extendedmetadata"
	metadatapb "github.com/elxgy/go-librespot/proto/spotify/metadata"
	netfortunepb "github.com/elxgy/go-librespot/proto/spotify/netfortune"
	playerpb "github.com/elxgy/go-librespot/proto/spotify/player"
	playlist4pb "github.com/elxgy/go-librespot/proto/spotify/playlist4"
	streamingpb "github.com/elxgy/go-librespot/proto/spotify/streaming"
	"google.golang.org/protobuf/proto"
)

// isRetryableHTTPStatus reports whether a spclient answer is a transient
// server-side failure worth the retry budget. 4xx answers (including 429
// throttling) are final: retrying adds load to an already unhappy server.
func isRetryableHTTPStatus(status int) bool {
	switch status {
	case http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

type Spclient struct {
	log librespot.Logger

	client *http.Client

	baseUrl     *url.URL
	clientToken string
	deviceId    string

	accessToken librespot.GetLogin5TokenFunc
}

func NewSpclient(ctx context.Context, log librespot.Logger, client *http.Client, addr librespot.GetAddressFunc, accessToken librespot.GetLogin5TokenFunc, deviceId, clientToken string) (*Spclient, error) {
	baseUrl, err := url.Parse(fmt.Sprintf("https://%s/", addr(ctx)))
	if err != nil {
		return nil, fmt.Errorf("invalid spclient base url: %w", err)
	}

	return &Spclient{
		log:         log,
		client:      client,
		baseUrl:     baseUrl,
		clientToken: clientToken,
		deviceId:    deviceId,
		accessToken: accessToken,
	}, nil
}

func (c *Spclient) innerRequest(ctx context.Context, method string, reqUrl *url.URL, query url.Values, header http.Header, body []byte) (*http.Response, error) {
	if c.clientToken == "" {
		return nil, fmt.Errorf("empty client token")
	}
	if query != nil {
		reqUrl.RawQuery = query.Encode()
	}

	req := &http.Request{
		URL:    reqUrl,
		Method: method,
		Header: http.Header{},
	}

	if header != nil {
		maps.Copy(req.Header, header)
	}

	req.Header.Set("Client-Token", c.clientToken)

	if body != nil {
		if req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/x-protobuf")
		}

		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(body)), nil
		}
	}

	var forceNewToken bool
	resp, err := backoff.RetryWithData(func() (*http.Response, error) {
		accessToken, err := c.accessToken(ctx, forceNewToken)
		if err != nil {
			// Fail with a permanent error if we can't get a new token. The caller should have already retried, there's
			// nothing we can do.
			return nil, backoff.Permanent(fmt.Errorf("failed obtaining spclient access token: %w", err))
		}

		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", accessToken))

		// The request body is consumed and closed by Client.Do. Recreate it
		// for every attempt.
		if req.GetBody != nil {
			req.Body, err = req.GetBody()
			if err != nil {
				return nil, backoff.Permanent(fmt.Errorf("failed recreating request body: %w", err))
			}
		}

		resp, err := c.client.Do(req.WithContext(ctx))
		if err != nil {
			return nil, err
		}

		if resp.StatusCode == http.StatusUnauthorized {
			_ = resp.Body.Close()

			forceNewToken = true
			return nil, fmt.Errorf("unauthorized")
		}

		if isRetryableHTTPStatus(resp.StatusCode) {
			status := resp.StatusCode
			_ = resp.Body.Close()

			c.log.Debugf("spclient request returned transient status %d, retrying...", status)
			return nil, fmt.Errorf("spclient request returned transient status %d", status)
		}

		return resp, nil
	}, backoff.WithContext(backoff.NewExponentialBackOff(), ctx))
	if err != nil {
		return nil, fmt.Errorf("spclient request failed: %w", err)
	}

	return resp, nil
}

func (c *Spclient) WebApiRequest(ctx context.Context, method string, path string, query url.Values, header http.Header, body []byte) (*http.Response, error) {
	reqPath, err := url.Parse("https://api.spotify.com/")
	if err != nil {
		panic("invalid api base url")
	}
	reqURL := reqPath.JoinPath(path)
	return c.innerRequest(ctx, method, reqURL, query, header, body)
}

func (c *Spclient) Request(ctx context.Context, method string, path string, query url.Values, header http.Header, body []byte) (*http.Response, error) {
	reqUrl := c.baseUrl.JoinPath(path)
	return c.innerRequest(ctx, method, reqUrl, query, header, body)
}

// RequestHm issues a request against an hm:// spclient URL, keeping any raw
// query string verbatim instead of percent-encoding "?" via JoinPath.
func (c *Spclient) RequestHm(ctx context.Context, method string, hmUrl string, header http.Header, body []byte) (*http.Response, error) {
	reqUrl, err := c.hmRequestUrl(hmUrl)
	if err != nil {
		return nil, err
	}

	return c.innerRequest(ctx, method, reqUrl, nil, header, body)
}

func (c *Spclient) hmRequestUrl(hmUrl string) (*url.URL, error) {
	if !strings.HasPrefix(hmUrl, "hm://") {
		return nil, fmt.Errorf("invalid hm url: %s", hmUrl)
	}

	path, rawQuery, _ := strings.Cut(strings.TrimPrefix(hmUrl, "hm://"), "?")

	reqUrl := c.baseUrl.JoinPath(path)
	reqUrl.RawQuery = rawQuery

	return reqUrl, nil
}

func (c *Spclient) PutConnectStateInactive(ctx context.Context, spotConnId string, notify bool) error {
	resp, err := c.Request(
		ctx,
		"PUT",
		fmt.Sprintf("/connect-state/v1/devices/%s/inactive", c.deviceId),
		url.Values{"notify": []string{strconv.FormatBool(notify)}},
		http.Header{
			"X-Spotify-Connection-Id": []string{spotConnId},
		},
		nil,
	)
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 204 {
		return fmt.Errorf("put state inactive request failed with status %d", resp.StatusCode)
	} else {
		c.log.Debug("put connect state inactive")
		return nil
	}
}

func (c *Spclient) PutConnectState(ctx context.Context, spotConnId string, reqProto *connectpb.PutStateRequest) error {
	reqBody, err := proto.Marshal(reqProto)
	if err != nil {
		return fmt.Errorf("failed marshalling PutStateRequest: %w", err)
	}
	_, err = c.putConnectState(ctx, spotConnId, reqProto.GetPutStateReason(), reqBody, false)
	return err
}

// PutConnectStateRaw PUTs an already marshalled PutStateRequest so callers can
// snapshot state on their owner goroutine before handing bytes to a worker.
func (c *Spclient) PutConnectStateRaw(ctx context.Context, spotConnId string, reason connectpb.PutStateReason, reqBody []byte) (*connectpb.Cluster, error) {
	return c.putConnectState(ctx, spotConnId, reason, reqBody, true)
}

func (c *Spclient) putConnectState(ctx context.Context, spotConnId string, reason connectpb.PutStateReason, reqBody []byte, parseCluster bool) (*connectpb.Cluster, error) {
	respBody, err := backoff.RetryWithData(func() ([]byte, error) {
		resp, err := c.Request(
			ctx,
			"PUT",
			fmt.Sprintf("/connect-state/v1/devices/%s", c.deviceId),
			nil,
			http.Header{
				"X-Spotify-Connection-Id": []string{spotConnId},
				"Content-Type":            []string{"application/x-protobuf"},
			},
			reqBody,
		)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			reqErr := fmt.Errorf("put state request failed with status %d", resp.StatusCode)
			if resp.StatusCode == http.StatusTooManyRequests {
				return nil, backoff.Permanent(&RateLimitedError{RetryAfter: parseRetryAfter(resp.Header), err: reqErr})
			}
			if resp.StatusCode >= 400 && resp.StatusCode < 500 {
				return nil, backoff.Permanent(reqErr)
			}
			return nil, reqErr
		}
		c.log.Debugf("put connect state because %s", reason)
		if !parseCluster {
			return nil, nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, backoff.Permanent(fmt.Errorf("failed reading Cluster response: %w", err))
		}
		return body, nil
	}, backoff.WithContext(backoff.WithMaxRetries(backoff.NewConstantBackOff(1*time.Second), 2), ctx))
	if err != nil {
		return nil, err
	}

	if !parseCluster {
		return nil, nil
	}

	var cluster connectpb.Cluster
	if err := proto.Unmarshal(respBody, &cluster); err != nil {
		return nil, fmt.Errorf("failed unmarshalling Cluster: %w", err)
	}

	return &cluster, nil
}

// RateLimitedError reports a connect-state 429; RetryAfter is the advised cooldown.
type RateLimitedError struct {
	RetryAfter time.Duration
	err        error
}

func (e *RateLimitedError) Error() string { return e.err.Error() }
func (e *RateLimitedError) Unwrap() error { return e.err }

// parseRetryAfter reads a Retry-After header (seconds or HTTP-date), with a default fallback.
func parseRetryAfter(h http.Header) time.Duration {
	const def = 10 * time.Second
	v := h.Get("Retry-After")
	if v == "" {
		return def
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return def
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return def
}

func (c *Spclient) ResolveStorageInteractive(ctx context.Context, fileId []byte, format *metadatapb.AudioFile_Format, prefetch bool) (*storagepb.StorageResolveResponse, error) {
	var path string
	if prefetch {
		path = fmt.Sprintf("/storage-resolve/v2/files/audio/interactive_prefetch/%d/%s", format.Number(), hex.EncodeToString(fileId))
	} else {
		path = fmt.Sprintf("/storage-resolve/v2/files/audio/interactive/%d/%s", format.Number(), hex.EncodeToString(fileId))
	}

	resp, err := c.Request(ctx, "GET", path, nil, nil, nil)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == 503 {
		c.log.Debugf("storage resolve returned service unavailable, retrying...")
		_ = resp.Body.Close()

		resp, err = c.Request(ctx, "GET", path, nil, nil, nil)
		if err != nil {
			return nil, err
		}
	}

	if resp.StatusCode != 200 {
		return nil, &librespot.HTTPStatusError{Endpoint: "storage resolve", StatusCode: resp.StatusCode}
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading response body: %w", err)
	}

	var protoResp storagepb.StorageResolveResponse
	if err := proto.Unmarshal(respBytes, &protoResp); err != nil {
		return nil, fmt.Errorf("failed unmarshalling StorageResolveResponse: %w", err)
	}

	return &protoResp, nil
}

func (c *Spclient) ExtendedMetadata(ctx context.Context, req *extmetadatapb.BatchedEntityRequest) (*extmetadatapb.BatchedExtensionResponse, error) {
	reqBody, err := proto.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed marshalling BatchedEntityRequest: %w", err)
	}

	resp, err := c.Request(ctx, "POST", "/extended-metadata/v0/extended-metadata", nil, nil, reqBody)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return nil, &librespot.HTTPStatusError{Endpoint: "extended metadata", StatusCode: resp.StatusCode}
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading response body: %w", err)
	}

	var protoResp extmetadatapb.BatchedExtensionResponse
	if err := proto.Unmarshal(respBytes, &protoResp); err != nil {
		return nil, fmt.Errorf("failed unmarshalling BatchedExtensionResponse: %w", err)
	}

	return &protoResp, nil
}

func (c *Spclient) ExtendedMetadataSimple(ctx context.Context, id librespot.SpotifyId, ext extmetadatapb.ExtensionKind, data proto.Message) error {
	resp, err := c.ExtendedMetadata(ctx, &extmetadatapb.BatchedEntityRequest{
		EntityRequest: []*extmetadatapb.EntityRequest{{
			EntityUri: id.Uri(),
			Query: []*extmetadatapb.ExtensionQuery{{
				ExtensionKind: ext,
			}},
		}},
	})
	if err != nil {
		return err
	}

	for _, item := range resp.ExtendedMetadata {
		if item.ExtensionKind != ext {
			continue
		}

		for _, extData := range item.ExtensionData {
			if extData.EntityUri != id.Uri() {
				continue
			}

			if extData.Header.StatusCode != 200 {
				return fmt.Errorf("extended metadata request returned status %d", extData.Header.StatusCode)
			}

			if err := extData.ExtensionData.UnmarshalTo(data); err != nil {
				return fmt.Errorf("failed unmarshalling extended metadata data: %w", err)
			}

			return nil
		}
	}

	return fmt.Errorf("extended metadata with kind %s not found", ext)
}

func (c *Spclient) PlaylistSignals(ctx context.Context, playlist librespot.SpotifyId, reqProto *playlist4pb.ListSignals, lenses []string) (*playlist4pb.SelectedListContent, error) {
	if playlist.Type() != librespot.SpotifyIdTypePlaylist {
		panic(fmt.Sprintf("invalid type: %s", playlist.Type()))
	}

	reqBody, err := proto.Marshal(reqProto)
	if err != nil {
		return nil, fmt.Errorf("failed marshalling ListSignals: %w", err)
	}

	resp, err := c.Request(ctx, "POST", fmt.Sprintf("/playlist/v2/playlist/%s/signals", playlist.Base62()), nil, http.Header{
		"Spotify-Apply-Lenses": lenses,
	}, reqBody)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("invalid status code from playlist signals: %d", resp.StatusCode)
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading response body: %w", err)
	}

	var protoResp playlist4pb.SelectedListContent
	if err := proto.Unmarshal(respBytes, &protoResp); err != nil {
		return nil, fmt.Errorf("failed unmarshalling SelectedListContent: %w", err)
	}

	return &protoResp, nil
}

// ContextResolveError reports a non-200 status from context resolution.
// Transient 5xx statuses are retried inside Request before reaching this error.
type ContextResolveError struct {
	StatusCode int
}

func (e *ContextResolveError) Error() string {
	return e.httpStatusError().Error()
}

func (e *ContextResolveError) Unwrap() error {
	return e.httpStatusError()
}

func (e *ContextResolveError) httpStatusError() *librespot.HTTPStatusError {
	return &librespot.HTTPStatusError{Endpoint: "context resolve", StatusCode: e.StatusCode}
}

// IsAccessDenied reports whether the backend refused the context to this
// account (403 or 404) rather than failing to produce it.
func (e *ContextResolveError) IsAccessDenied() bool {
	return e.StatusCode == http.StatusForbidden || e.StatusCode == http.StatusNotFound
}

func (c *Spclient) ContextResolve(ctx context.Context, uri string) (*connectpb.Context, error) {
	if librespot.InferSpotifyIdTypeFromContextUri(uri) == librespot.SpotifyIdTypeUnknown {
		return nil, fmt.Errorf("unsupported context type: %s", uri)
	}

	// Build playlists via the playlist service so mixed track+episode playlists
	// keep their episodes; fall back to context-resolve on any failure so
	// callers still receive ContextResolveError on refusals.
	if id, err := librespot.SpotifyIdFromUri(uri); err == nil && id.Type() == librespot.SpotifyIdTypePlaylist {
		spotCtx, err := c.PlaylistContext(ctx, *id)
		if err == nil {
			return spotCtx, nil
		}
		c.log.WithError(err).Debugf("failed building playlist context for %s, resolving it instead", uri)
	}

	resp, err := c.Request(ctx, "GET", fmt.Sprintf("/context-resolve/v1/%s", uri), nil, nil, nil)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return nil, &ContextResolveError{StatusCode: resp.StatusCode}
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading response body: %w", err)
	}

	var context connectpb.Context
	if err := json.Unmarshal(respBytes, &context); err != nil {
		return nil, fmt.Errorf("failed json unmarshalling Context: %w", err)
	}

	return &context, nil
}

func (c *Spclient) ContextResolveAutoplay(ctx context.Context, reqProto *playerpb.AutoplayContextRequest) (*connectpb.Context, error) {
	reqBody, err := proto.Marshal(reqProto)
	if err != nil {
		return nil, fmt.Errorf("failed marshalling AutoplayContextRequest: %w", err)
	}

	resp, err := c.Request(ctx, "POST", "/context-resolve/v1/autoplay", nil, nil, reqBody)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("invalid status code from context resolve autoplay: %d", resp.StatusCode)
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading response body: %w", err)
	}

	var context connectpb.Context
	if err := json.Unmarshal(respBytes, &context); err != nil {
		return nil, fmt.Errorf("failed json unmarshalling Context: %w", err)
	}

	return &context, nil
}

func (c *Spclient) GetAccessToken(ctx context.Context, force bool) (string, error) {
	return c.accessToken(ctx, force)
}

func (c *Spclient) NetFortune(ctx context.Context, bandwidth int) (*netfortunepb.NetFortuneV2Response, error) {
	resp, err := c.Request(ctx, "GET", "/net-fortune/v2/fortune", url.Values{
		"bandwidth": []string{fmt.Sprintf("%d", bandwidth)},
	}, nil, nil)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("invalid status code from net fortune: %d", resp.StatusCode)
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading response body: %w", err)
	}

	var fortune netfortunepb.NetFortuneV2Response
	if err := proto.Unmarshal(respBytes, &fortune); err != nil {
		return nil, fmt.Errorf("failed json unmarshalling NetFortuneV2Response: %w", err)
	}

	return &fortune, nil
}

func (c *Spclient) PublishEvents(ctx context.Context, reqProto *eventsenderpb.PublishEventsRequest) (*eventsenderpb.PublishEventsResponse, error) {
	reqBody, err := proto.Marshal(reqProto)
	if err != nil {
		return nil, fmt.Errorf("failed marshalling PublishEventsRequest: %w", err)
	}

	resp, err := c.Request(ctx, "POST", "/gabo-receiver-service/v3/events/", nil, nil, reqBody)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("invalid status code from gabo events receiver: %d", resp.StatusCode)
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading response body: %w", err)
	}

	var respProto eventsenderpb.PublishEventsResponse
	if err := proto.Unmarshal(respBytes, &respProto); err != nil {
		return nil, fmt.Errorf("failed json unmarshalling PublishEventsResponse: %w", err)
	}

	return &respProto, nil
}

func (c *Spclient) PlayPlayRequest(ctx context.Context, fileId []byte, reqProto *streamingpb.PlayPlayLicenseRequest) (*streamingpb.PlayPlayLicenseResponse, error) {
	reqBody, err := proto.Marshal(reqProto)
	if err != nil {
		return nil, fmt.Errorf("failed marshalling PlayPlayLicenseRequest: %w", err)
	}

	resp, err := c.Request(ctx, "POST", fmt.Sprintf("/playplay/v1/key/%x", fileId), nil, nil, reqBody)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return nil, &librespot.HTTPStatusError{Endpoint: "playplay license request", StatusCode: resp.StatusCode}
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading response body: %w", err)
	}

	var respProto streamingpb.PlayPlayLicenseResponse
	if err := proto.Unmarshal(respBytes, &respProto); err != nil {
		return nil, fmt.Errorf("failed json unmarshalling PlayPlayLicenseResponse: %w", err)
	}

	return &respProto, nil
}

func (c *Spclient) ResolveTrackOrEpisodeMetadata(ctx context.Context, uri string) (name, artist string, durationMS int, err error) {
	spotId, err := librespot.SpotifyIdFromUri(uri)
	if err != nil {
		return "", "", 0, err
	}
	id := *spotId
	switch id.Type() {
	case librespot.SpotifyIdTypeTrack:
		var track metadatapb.Track
		if err := c.ExtendedMetadataSimple(ctx, id, extmetadatapb.ExtensionKind_TRACK_V4, &track); err != nil {
			return "", "", 0, err
		}
		if track.Name != nil {
			name = *track.Name
		}
		if len(track.Artist) > 0 && track.Artist[0].Name != nil {
			artist = *track.Artist[0].Name
		}
		if track.Duration != nil {
			durationMS = int(*track.Duration)
		}
		return name, artist, durationMS, nil
	case librespot.SpotifyIdTypeEpisode:
		var ep metadatapb.Episode
		if err := c.ExtendedMetadataSimple(ctx, id, extmetadatapb.ExtensionKind_EPISODE_V4, &ep); err != nil {
			return "", "", 0, err
		}
		if ep.Name != nil {
			name = *ep.Name
		}
		if ep.Show != nil && ep.Show.Name != nil {
			artist = *ep.Show.Name
		}
		if ep.Duration != nil {
			durationMS = int(*ep.Duration)
		}
		return name, artist, durationMS, nil
	default:
		return "", "", 0, fmt.Errorf("unsupported type for metadata: %s", id.Type())
	}
}

// ResolvedEntry holds the result of resolving a single track or episode.
type ResolvedEntry struct {
	Name       string
	Artist     string
	DurationMS int
	// AlbumCoverFileId is the best album cover image id for the "default"
	// size, or nil when the entry has no cover art.
	AlbumCoverFileId []byte
}

func resolvedEntryFromTrack(track *metadatapb.Track) ResolvedEntry {
	var entry ResolvedEntry
	if track.Name != nil {
		entry.Name = *track.Name
	}
	if len(track.Artist) > 0 && track.Artist[0].Name != nil {
		entry.Artist = *track.Artist[0].Name
	}
	if track.Duration != nil {
		entry.DurationMS = int(*track.Duration)
	}
	if track.Album != nil {
		albumCoverId := librespot.GetBestImageIdForSize(track.Album.Cover, "default")
		if albumCoverId == nil && track.Album.CoverGroup != nil {
			albumCoverId = librespot.GetBestImageIdForSize(track.Album.CoverGroup.Image, "default")
		}
		entry.AlbumCoverFileId = albumCoverId
	}
	return entry
}

func resolvedEntryFromEpisode(ep *metadatapb.Episode) ResolvedEntry {
	var entry ResolvedEntry
	if ep.Name != nil {
		entry.Name = *ep.Name
	}
	if ep.Show != nil && ep.Show.Name != nil {
		entry.Artist = *ep.Show.Name
	}
	if ep.Duration != nil {
		entry.DurationMS = int(*ep.Duration)
	}
	if ep.CoverImage != nil {
		entry.AlbumCoverFileId = librespot.GetBestImageIdForSize(ep.CoverImage.Image, "default")
	}
	return entry
}

// ResolveTrackOrEpisodeMetadataBatch resolves metadata for multiple URIs in a single
// HTTP request. This is much faster than calling ResolveTrackOrEpisodeMetadata in a loop.
func (c *Spclient) ResolveTrackOrEpisodeMetadataBatch(ctx context.Context, uris []string) (map[string]ResolvedEntry, error) {
	if len(uris) == 0 {
		return nil, nil
	}

	entities := make([]*extmetadatapb.EntityRequest, 0, len(uris))
	for _, uri := range uris {
		spotId, err := librespot.SpotifyIdFromUri(uri)
		if err != nil {
			continue
		}
		id := *spotId
		var ext extmetadatapb.ExtensionKind
		switch id.Type() {
		case librespot.SpotifyIdTypeTrack:
			ext = extmetadatapb.ExtensionKind_TRACK_V4
		case librespot.SpotifyIdTypeEpisode:
			ext = extmetadatapb.ExtensionKind_EPISODE_V4
		default:
			continue
		}
		entities = append(entities, &extmetadatapb.EntityRequest{
			EntityUri: id.Uri(),
			Query: []*extmetadatapb.ExtensionQuery{{
				ExtensionKind: ext,
			}},
		})
	}

	if len(entities) == 0 {
		return nil, nil
	}

	resp, err := c.ExtendedMetadata(ctx, &extmetadatapb.BatchedEntityRequest{
		EntityRequest: entities,
	})
	if err != nil {
		return nil, err
	}

	result := make(map[string]ResolvedEntry, len(entities))
	for _, item := range resp.ExtendedMetadata {
		for _, extData := range item.ExtensionData {
			if extData.Header.StatusCode != 200 {
				continue
			}
			entry := ResolvedEntry{}
			switch item.ExtensionKind {
			case extmetadatapb.ExtensionKind_TRACK_V4:
				var track metadatapb.Track
				if err := extData.ExtensionData.UnmarshalTo(&track); err != nil {
					continue
				}
				entry = resolvedEntryFromTrack(&track)
			case extmetadatapb.ExtensionKind_EPISODE_V4:
				var ep metadatapb.Episode
				if err := extData.ExtensionData.UnmarshalTo(&ep); err != nil {
					continue
				}
				entry = resolvedEntryFromEpisode(&ep)
			default:
				continue
			}
			if entry.Name != "" {
				result[extData.EntityUri] = entry
			}
		}
	}
	return result, nil
}
