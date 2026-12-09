//go:build test_unit

package spclient

import (
	"context"
	"errors"
	"net/http/httptest"
	"time"

	librespot "github.com/elxgy/go-librespot"
	"net/http"
	"net/url"
	"testing"
)

func TestEmptyClientTokenFailsBeforeRequest(t *testing.T) {
	c := &Spclient{}
	u, _ := url.Parse("https://example.invalid/")
	if _, err := c.innerRequest(context.Background(), http.MethodGet, u, nil, nil, nil); err == nil {
		t.Fatal("empty client token was accepted")
	}
}

func TestRevokedTokenRefreshIsBoundedByCaller(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	url, _ := url.Parse(server.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	forced := false
	c := &Spclient{log: &librespot.NullLogger{}, client: server.Client(), clientToken: "client", accessToken: func(_ context.Context, force bool) (string, error) {
		if force {
			forced = true
			cancel()
		}
		return "rejected", nil
	}}
	_, err := c.innerRequest(ctx, http.MethodGet, url, nil, nil, nil)
	if !forced || !errors.Is(err, context.Canceled) {
		t.Fatalf("forced=%v error=%v", forced, err)
	}
}
