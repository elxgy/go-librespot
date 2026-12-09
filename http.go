package go_librespot

import (
	"net/http"
	"time"
)

// NewHttpClient returns an HTTP client configured with HTTP/2 keepalive pings
// so pooled connections whose network path silently drops are closed and redialed.
func NewHttpClient() *http.Client {
	return newHttpClient(15*time.Second, 10*time.Second)
}

func newHttpClient(pingAfter, pingTimeout time.Duration) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: pingAfter,
		PingTimeout:     pingTimeout,
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: t}
}
