package player

import (
	"bytes"
	"errors"
	"io"
	"sync"

	librespot "github.com/elxgy/go-librespot"
	metadatapb "github.com/elxgy/go-librespot/proto/spotify/metadata"
)

type closeOnceSource struct {
	librespot.AudioSource
	once sync.Once
	err  error
}

func (s *closeOnceSource) Close() error {
	s.once.Do(func() { s.err = s.AudioSource.Close() })
	return s.err
}

type Stream struct {
	PlaybackId []byte

	// RequestedId is the id this stream was created for, before any relinking
	// to an alternative track. Callers keep referring to the stream by the id
	// they requested, which may differ from the media's own id.
	RequestedId librespot.SpotifyId

	Source librespot.AudioSource
	Media  *librespot.Media
	File   *metadatapb.AudioFile

	cancelIO  func()
	closers   []io.Closer
	closeOnce sync.Once
	closeErr  error
}

// WrapStream attaches close-once source protection and owned closers to a stream.
func WrapStream(playbackId []byte, requestedId librespot.SpotifyId, source librespot.AudioSource, media *librespot.Media, file *metadatapb.AudioFile, closers ...io.Closer) *Stream {
	if source != nil {
		if _, ok := source.(*closeOnceSource); !ok {
			source = &closeOnceSource{AudioSource: source}
		}
	}
	return &Stream{
		PlaybackId:  playbackId,
		RequestedId: requestedId,
		Source:      source,
		Media:       media,
		File:        file,
		closers:     closers,
	}
}

func (s *Stream) Is(id librespot.SpotifyId) bool {
	// A restricted track may have been relinked to an alternative with a
	// different gid (see getUnrestrictedTrack); without this check a
	// prefetched stream for such a track is never recognized and gets loaded
	// again from scratch, discarding the already-playing prefetched audio.
	if id.Type() == s.RequestedId.Type() && bytes.Equal(id.Id(), s.RequestedId.Id()) {
		return true
	}

	if id.Type() == librespot.SpotifyIdTypeTrack && s.Media.IsTrack() {
		return bytes.Equal(id.Id(), s.Media.Track().Gid)
	} else if id.Type() == librespot.SpotifyIdTypeEpisode && s.Media.IsEpisode() {
		return bytes.Equal(id.Id(), s.Media.Episode().Gid)
	} else {
		return false
	}
}

func (s *Stream) CancelIO() {
	if s != nil && s.cancelIO != nil {
		s.cancelIO()
	}
}

func (s *Stream) Close() error {
	s.closeOnce.Do(func() {
		if closer, ok := s.Source.(io.Closer); ok {
			s.closeErr = closer.Close()
		}
		for _, c := range s.closers {
			s.closeErr = errors.Join(s.closeErr, c.Close())
		}
	})
	return s.closeErr
}
