//go:build test_unit

package spclient

import (
	"context"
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
