//go:build test_unit

package login5

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRefreshWaitRespectsContext(t *testing.T) {
	c := newTestLogin5()
	c.loginOkExp = time.Now().Add(-time.Second)
	c.refreshOnce.Do(func() { c.refreshSlot = make(chan struct{}, 1) })
	c.refreshSlot <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := c.AccessToken()(ctx, false)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}
