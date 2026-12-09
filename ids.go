package go_librespot

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"regexp"
	"strings"

	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
)

var UriRegexp = regexp.MustCompile("^spotify:([a-z]+):([0-9a-zA-Z]{21,22})$")

// ContextUriType extracts the type segment of a Spotify context URI,
// handling user-scoped URIs like spotify:user:<name>:playlist:<id>.
func ContextUriType(uri string) string {
	parts := strings.Split(uri, ":")
	if len(parts) < 3 || parts[0] != "spotify" {
		return ""
	}

	if parts[1] == "user" && len(parts) >= 4 {
		return parts[3]
	}

	return parts[1]
}

// InferSpotifyIdTypeFromContextUri returns the item type held by a context URI,
// or SpotifyIdTypeUnknown for unrecognized URIs.
func InferSpotifyIdTypeFromContextUri(uri string) SpotifyIdType {
	switch ContextUriType(uri) {
	case "episode", "show", "chapter", "audiobook":
		return SpotifyIdTypeEpisode

	case "album", "artist", "playlist", "track", "station", "dailymix",
		"collection", "top", "trackset", "list", "local", "concept",
		"running", "genre", "radio", "folder":
		if strings.HasSuffix(uri, ":collection:your-episodes") {
			return SpotifyIdTypeEpisode
		}
		return SpotifyIdTypeTrack

	default:
		return SpotifyIdTypeUnknown
	}
}

// WebApiTrackListUri is the placeholder URI the Web API attaches to inline
// item lists played via "uris" rather than "context_uri".
const WebApiTrackListUri = "spotify:webapi"

// IsWebApiTrackListUri reports whether uri is WebApiTrackListUri, with or
// without a trailing id segment.
func IsWebApiTrackListUri(uri string) bool {
	return uri == WebApiTrackListUri || strings.HasPrefix(uri, WebApiTrackListUri+":")
}

// InferSpotifyIdTypeFromContext infers the item type of a context, falling back
// to its inline items for bare or spotify:webapi track lists.
func InferSpotifyIdTypeFromContext(ctx *connectpb.Context) SpotifyIdType {
	if uri := ctx.GetUri(); uri != "" && !IsWebApiTrackListUri(uri) {
		return InferSpotifyIdTypeFromContextUri(uri)
	}

	hasItems := false
	for _, page := range ctx.GetPages() {
		for _, track := range page.Tracks {
			hasItems = true
			if m := UriRegexp.FindStringSubmatch(track.Uri); m != nil {
				switch typ := SpotifyIdType(m[1]); typ {
				case SpotifyIdTypeTrack, SpotifyIdTypeEpisode:
					return typ
				}
			}
		}
	}

	if hasItems {
		return SpotifyIdTypeTrack
	}
	return SpotifyIdTypeUnknown
}

func ContextTrackToProvidedTrack(typ SpotifyIdType, track *connectpb.ContextTrack) *connectpb.ProvidedTrack {
	var uri string
	if len(track.Uri) > 0 {
		uri = track.Uri
	} else if len(track.Gid) > 0 {
		uri = SpotifyIdFromGid(typ, track.Gid).Uri()
	} else {
		panic("invalid context track")
	}

	artistUri, _ := track.Metadata["artist_uri"]
	albumUri, _ := track.Metadata["album_uri"]

	provider := "context"
	if val := track.Metadata["is_queued"]; val == "true" {
		provider = "queue"
	} else if val = track.Metadata["autoplay.is_autoplay"]; val == "true" {
		provider = "autoplay"
	}

	return &connectpb.ProvidedTrack{
		Uri:       uri,
		Uid:       track.Uid,
		Metadata:  track.Metadata,
		ArtistUri: artistUri,
		AlbumUri:  albumUri,
		Provider:  provider,
	}
}

type SpotifyIdType string

const (
	SpotifyIdTypeTrack    SpotifyIdType = "track"
	SpotifyIdTypeEpisode  SpotifyIdType = "episode"
	SpotifyIdTypePlaylist SpotifyIdType = "playlist"
	SpotifyIdTypeAlbum    SpotifyIdType = "album"
	SpotifyIdTypeArtist   SpotifyIdType = "artist"
	SpotifyIdTypeShow     SpotifyIdType = "show"
	SpotifyIdTypeUnknown  SpotifyIdType = ""
)

type SpotifyId struct {
	typ SpotifyIdType
	id  []byte
}

func (id SpotifyId) Type() SpotifyIdType {
	return id.typ
}

func (id SpotifyId) Id() []byte {
	return id.id
}

func (id SpotifyId) Hex() string {
	return hex.EncodeToString(id.id)
}

func (id SpotifyId) Base62() string {
	return GidToBase62(id.id)
}

func (id SpotifyId) Uri() string {
	return fmt.Sprintf("spotify:%s:%s", id.Type(), id.Base62())
}

func (id SpotifyId) String() string {
	return id.Uri()
}

func GidToBase62(id []byte) string {
	s := new(big.Int).SetBytes(id).Text(62)
	return strings.Repeat("0", 22-len(s)) + s
}

func SpotifyIdFromGid(typ SpotifyIdType, id []byte) SpotifyId {
	if len(id) != 16 {
		panic(fmt.Sprintf("invalid gid: %s", hex.EncodeToString(id)))
	}

	return SpotifyId{typ, id}
}

func SpotifyIdFromBase62(typ SpotifyIdType, id string) (*SpotifyId, error) {
	var i big.Int
	_, ok := i.SetString(id, 62)
	if !ok {
		return nil, fmt.Errorf("failed decoding base62: %s", id)
	}

	return &SpotifyId{typ, i.FillBytes(make([]byte, 16))}, nil
}

func SpotifyIdFromUri(uri string) (_ *SpotifyId, err error) {
	matches := UriRegexp.FindStringSubmatch(uri)
	if len(matches) == 0 {
		return nil, fmt.Errorf("invalid uri: %s", uri)
	}

	return SpotifyIdFromBase62(SpotifyIdType(matches[1]), matches[2])
}

func NormalizeSpotifyId(uriOrId string) string {
	s := strings.TrimSpace(uriOrId)
	if s == "" {
		return ""
	}
	id, err := SpotifyIdFromUri(s)
	if err != nil {
		return s
	}
	return id.Base62()
}
