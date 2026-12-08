//go:build test_unit

package spclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"google.golang.org/protobuf/proto"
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

func TestPutConnectStateRawAndDelegation(t *testing.T) {
	reqProto := &connectpb.PutStateRequest{
		PutStateReason: connectpb.PutStateReason_PLAYER_STATE_CHANGED,
		IsActive:       true,
	}
	wantReqBytes, err := proto.Marshal(reqProto)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	wantCluster := &connectpb.Cluster{
		ActiveDeviceId:     "test-device",
		ChangedTimestampMs: 123456789,
		Device: map[string]*connectpb.DeviceInfo{
			"test-device": {PublicIp: "203.0.113.7"},
		},
	}
	clusterBytes, err := proto.Marshal(wantCluster)
	if err != nil {
		t.Fatalf("marshal cluster: %v", err)
	}

	t.Run("raw returns decoded cluster and headers", func(t *testing.T) {
		var gotMethod, gotPath, gotConnID, gotContentType string
		var gotBody []byte
		c, _ := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotConnID = r.Header.Get("X-Spotify-Connection-Id")
			gotContentType = r.Header.Get("Content-Type")
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(clusterBytes)
		})

		gotCluster, err := c.PutConnectStateRaw(context.Background(), "conn-123", reqProto.PutStateReason, wantReqBytes)
		if err != nil {
			t.Fatalf("PutConnectStateRaw failed: %v", err)
		}
		if gotMethod != http.MethodPut || gotPath != "/connect-state/v1/devices/test-device" {
			t.Fatalf("unexpected request %s %s", gotMethod, gotPath)
		}
		if gotConnID != "conn-123" || gotContentType != "application/x-protobuf" {
			t.Fatalf("unexpected headers conn=%q content-type=%q", gotConnID, gotContentType)
		}
		if !bytes.Equal(gotBody, wantReqBytes) {
			t.Fatalf("request body mismatch: got %x, want %x", gotBody, wantReqBytes)
		}
		if gotCluster.ActiveDeviceId != wantCluster.ActiveDeviceId ||
			gotCluster.ChangedTimestampMs != wantCluster.ChangedTimestampMs ||
			gotCluster.Device["test-device"].GetPublicIp() != "203.0.113.7" {
			t.Fatalf("unexpected cluster: %+v", gotCluster)
		}
	})

	t.Run("PutConnectState marshals and delegates", func(t *testing.T) {
		var gotBody []byte
		c, _ := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		})

		if err := c.PutConnectState(context.Background(), "conn-456", reqProto); err != nil {
			t.Fatalf("PutConnectState failed: %v", err)
		}
		if !bytes.Equal(gotBody, wantReqBytes) {
			t.Fatalf("delegated body mismatch: got %x, want %x", gotBody, wantReqBytes)
		}
	})

	t.Run("unparseable cluster body fails", func(t *testing.T) {
		c, _ := newTestSpclient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte{0xff, 0xff, 0xff, 0xff})
		})

		_, err := c.PutConnectStateRaw(context.Background(), "conn-bad", reqProto.PutStateReason, wantReqBytes)
		if err == nil || !strings.Contains(err.Error(), "failed unmarshalling Cluster") {
			t.Fatalf("got %v, want unmarshalling Cluster error", err)
		}
	})

	t.Run("429 returns RateLimitedError without retry", func(t *testing.T) {
		var calls atomic.Int32
		c, _ := newTestSpclient(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Retry-After", "17")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error_type":"rate_limited","message":"slow down"}`))
		})

		_, err := c.PutConnectStateRaw(context.Background(), "conn-429", reqProto.PutStateReason, wantReqBytes)
		var rateErr *RateLimitedError
		if !errors.As(err, &rateErr) {
			t.Fatalf("got %v, want *RateLimitedError", err)
		}
		if rateErr.RetryAfter != 17*time.Second {
			t.Fatalf("RetryAfter = %v, want 17s", rateErr.RetryAfter)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 attempt on 429, got %d", calls.Load())
		}
	})

	t.Run("accepted response read failure is not retried", func(t *testing.T) {
		var calls atomic.Int32
		c, _ := newTestSpclient(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Length", "10")
			_, _ = w.Write([]byte{1})
		})
		_, err := c.PutConnectStateRaw(context.Background(), "conn", reqProto.PutStateReason, wantReqBytes)
		if err == nil || calls.Load() != 1 {
			t.Fatalf("got error %v and %d calls", err, calls.Load())
		}
	})

	t.Run("bodyless 429 retains cooldown", func(t *testing.T) {
		var calls atomic.Int32
		c, _ := newTestSpclient(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Retry-After", "17")
			w.WriteHeader(http.StatusTooManyRequests)
		})
		_, err := c.PutConnectStateRaw(context.Background(), "conn", reqProto.PutStateReason, wantReqBytes)
		var rateErr *RateLimitedError
		if !errors.As(err, &rateErr) || rateErr.RetryAfter != 17*time.Second || calls.Load() != 1 {
			t.Fatalf("got error %v and %d calls", err, calls.Load())
		}
	})

	t.Run("stalled 429 body does not delay cooldown", func(t *testing.T) {
		bodyRelease := make(chan struct{})
		started := make(chan struct{})
		defer close(bodyRelease)
		c, _ := newTestSpclient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "17")
			w.WriteHeader(http.StatusTooManyRequests)
			w.(http.Flusher).Flush()
			close(started)
			<-bodyRelease
		})
		type result struct {
			err error
		}
		resultCh := make(chan result, 1)
		go func() {
			_, err := c.PutConnectStateRaw(context.Background(), "conn", reqProto.PutStateReason, wantReqBytes)
			resultCh <- result{err: err}
		}()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("server did not flush the 429 headers")
		}
		select {
		case got := <-resultCh:
			var rateErr *RateLimitedError
			if !errors.As(got.err, &rateErr) || rateErr.RetryAfter != 17*time.Second {
				t.Fatalf("got %v, want 17s RateLimitedError", got.err)
			}
		case <-time.After(250 * time.Millisecond):
			t.Fatal("429 cooldown waited for the stalled response body")
		}
	})

	t.Run("legacy 200 ignores malformed response", func(t *testing.T) {
		c, _ := newTestSpclient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte{0xff})
		})
		if err := c.PutConnectState(context.Background(), "conn", reqProto); err != nil {
			t.Fatalf("legacy PUT failed: %v", err)
		}
	})

	t.Run("400 fails permanently without retry", func(t *testing.T) {
		var calls atomic.Int32
		c, _ := newTestSpclient(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error_type":"bad_request","message":"invalid payload"}`))
		})

		_, err := c.PutConnectStateRaw(context.Background(), "conn-400", reqProto.PutStateReason, wantReqBytes)
		if err == nil || !strings.Contains(err.Error(), "status 400") {
			t.Fatalf("got %v, want status 400 error", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 attempt on 400, got %d", calls.Load())
		}
	})

	t.Run("transient 502 retries and returns cluster", func(t *testing.T) {
		var calls atomic.Int32
		c, _ := newTestSpclient(t, func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(clusterBytes)
		})

		gotCluster, err := c.PutConnectStateRaw(context.Background(), "conn-502", reqProto.PutStateReason, wantReqBytes)
		if err != nil {
			t.Fatalf("expected retry to succeed, got %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected 2 attempts across 502 retry, got %d", calls.Load())
		}
		if gotCluster.ActiveDeviceId != wantCluster.ActiveDeviceId {
			t.Fatalf("unexpected cluster after retry: %+v", gotCluster)
		}
	})
}
