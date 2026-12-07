//go:build test_unit

package spclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
)

func newTestSpclient(t *testing.T, handler http.HandlerFunc) (*Spclient, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	baseURL, err := url.Parse(server.URL + "/")
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	c := &Spclient{
		log:         &librespot.NullLogger{},
		client:      server.Client(),
		baseUrl:     baseURL,
		clientToken: "test-client-token",
		deviceId:    "test-device",
		accessToken: func(_ context.Context, _ bool) (string, error) { return "test-access-token", nil },
	}
	return c, server
}

func TestContextResolveErrorTypingAndHTTPStatusUnwrap(t *testing.T) {
	const uri = "spotify:playlist:37i9dQZF1DX8vwRmUsEIMT"

	cases := []struct {
		status int
		denied bool
	}{
		{http.StatusForbidden, true},
		{http.StatusNotFound, true},
		{http.StatusBadRequest, false},
		{http.StatusTooManyRequests, false},
	}

	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var gotPath string
			c, _ := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.WriteHeader(tc.status)
			})

			_, err := c.ContextResolve(context.Background(), uri)
			if err == nil {
				t.Fatalf("expected error for status %d", tc.status)
			}
			if gotPath != "/context-resolve/v1/"+uri {
				t.Fatalf("request path = %q, want %q", gotPath, "/context-resolve/v1/"+uri)
			}

			var resolveErr *ContextResolveError
			if !errors.As(err, &resolveErr) {
				t.Fatalf("errors.As(*ContextResolveError) failed for %v", err)
			}
			if resolveErr.StatusCode != tc.status {
				t.Fatalf("StatusCode = %d, want %d", resolveErr.StatusCode, tc.status)
			}
			if resolveErr.IsAccessDenied() != tc.denied {
				t.Fatalf("IsAccessDenied() = %v, want %v", resolveErr.IsAccessDenied(), tc.denied)
			}

			var httpErr *librespot.HTTPStatusError
			if !errors.As(err, &httpErr) {
				t.Fatalf("errors.As(*HTTPStatusError) failed for %v", err)
			}
			if httpErr.StatusCode != tc.status || httpErr.Endpoint != "context resolve" {
				t.Fatalf("HTTPStatusError = %+v, want endpoint 'context resolve' status %d", httpErr, tc.status)
			}
			wantMsg := fmt.Sprintf("invalid status code from context resolve: %d", tc.status)
			if err.Error() != wantMsg {
				t.Fatalf("Error() = %q, want %q", err.Error(), wantMsg)
			}

			// Verify NewContextResolver wraps without breaking errors.As for either type.
			_, err = NewContextResolver(context.Background(), &librespot.NullLogger{}, c, &connectpb.Context{Uri: uri})
			var wrappedResolve *ContextResolveError
			var wrappedHTTP *librespot.HTTPStatusError
			if !errors.As(err, &wrappedResolve) || wrappedResolve.IsAccessDenied() != tc.denied {
				t.Fatalf("wrapped ContextResolveError lost: %v", err)
			}
			if !errors.As(err, &wrappedHTTP) || wrappedHTTP.StatusCode != tc.status {
				t.Fatalf("wrapped HTTPStatusError lost: %v", err)
			}
		})
	}
}

func TestContextResolveSuccess(t *testing.T) {
	const uri = "spotify:playlist:37i9dQZF1DX8vwRmUsEIMT"
	c, _ := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(&connectpb.Context{
			Uri: uri,
			Pages: []*connectpb.ContextPage{{
				Tracks: []*connectpb.ContextTrack{{Uri: "spotify:track:abc"}},
			}},
		})
	})

	ctxObj, err := c.ContextResolve(context.Background(), uri)
	if err != nil {
		t.Fatalf("ContextResolve failed: %v", err)
	}
	if ctxObj.Uri != uri || len(ctxObj.Pages) != 1 || len(ctxObj.Pages[0].Tracks) != 1 {
		t.Fatalf("unexpected resolved context: %+v", ctxObj)
	}
}
