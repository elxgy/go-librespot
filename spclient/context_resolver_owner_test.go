//go:build test_unit

package spclient

import (
	"context"
	"testing"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
)

func TestPageFetchRejectsAnotherResolver(t *testing.T) {
	newResolver := func() *ContextResolver {
		r, err := NewContextResolver(context.Background(), &librespot.NullLogger{}, nil, &connectpb.Context{
			Uri:   "spotify:playlist:test",
			Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{{Uri: "spotify:track:test"}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first, second := newResolver(), newResolver()
	fetch, err := first.NextPageFetch(0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.FetchPage(context.Background(), fetch); err == nil {
		t.Fatal("another resolver accepted fetch")
	}
	result, err := first.FetchPage(context.Background(), fetch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.ApplyPage(result); err == nil {
		t.Fatal("another resolver accepted result")
	}
	if _, err := first.ApplyPage(result); err != nil {
		t.Fatal(err)
	}
}
