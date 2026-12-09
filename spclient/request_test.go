//go:build test_unit

package spclient_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/elxgy/go-librespot/spclient"
	"github.com/stretchr/testify/suite"
)

type recordedRequest struct {
	method string
	path   string
	query  url.Values
	header http.Header
	body   []byte
}

type RequestSuite struct {
	suite.Suite

	server   *httptest.Server
	spclient *spclient.Spclient

	mu       sync.Mutex
	received []recordedRequest
	handler  func(attempt int, w http.ResponseWriter)
}

func (suite *RequestSuite) SetupTest() {
	suite.received = nil
	suite.handler = func(int, http.ResponseWriter) {}

	suite.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		suite.mu.Lock()
		attempt := len(suite.received)
		suite.received = append(suite.received, recordedRequest{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.Query(),
			header: r.Header.Clone(),
			body:   body,
		})
		handler := suite.handler
		suite.mu.Unlock()

		handler(attempt, w)
	}))

	client := suite.server.Client()
	client.Timeout = 5 * time.Second

	host := strings.TrimPrefix(suite.server.URL, "https://")

	var err error
	suite.spclient, err = spclient.NewSpclient(
		suite.T().Context(),
		&librespot.NullLogger{},
		client,
		func(context.Context) string { return host },
		func(_ context.Context, force bool) (string, error) {
			if force {
				return "fresh-token", nil
			}
			return "cached-token", nil
		},
		"device-id",
		"client-token",
	)
	suite.Require().NoError(err)
}

func (suite *RequestSuite) TearDownTest() {
	suite.server.Close()
}

func (suite *RequestSuite) requests() []recordedRequest {
	suite.mu.Lock()
	defer suite.mu.Unlock()
	return append([]recordedRequest(nil), suite.received...)
}

func (suite *RequestSuite) answerWith(answers ...func(w http.ResponseWriter)) {
	suite.handler = func(attempt int, w http.ResponseWriter) {
		if attempt >= len(answers) {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		answers[attempt](w)
	}
}

func (suite *RequestSuite) TestSetsProtobufContentTypeForBodies() {
	resp, err := suite.spclient.Request(suite.T().Context(), "POST", "/x", nil, nil, []byte("payload"))
	suite.Require().NoError(err)
	defer func() { _ = resp.Body.Close() }()

	got := suite.requests()
	suite.Require().Len(got, 1)
	suite.Equal("application/x-protobuf", got[0].header.Get("Content-Type"))
	suite.Equal([]byte("payload"), got[0].body)
}

func (suite *RequestSuite) TestKeepsCallerContentType() {
	header := http.Header{"Content-Type": []string{"application/vnd.collection-v2.spotify.proto"}}
	resp, err := suite.spclient.Request(suite.T().Context(), "POST", "/x", nil, header, []byte("payload"))
	suite.Require().NoError(err)
	defer func() { _ = resp.Body.Close() }()

	suite.Equal("application/vnd.collection-v2.spotify.proto", suite.requests()[0].header.Get("Content-Type"))
}

func (suite *RequestSuite) TestNoContentTypeWithoutBody() {
	resp, err := suite.spclient.Request(suite.T().Context(), "GET", "/x", nil, nil, nil)
	suite.Require().NoError(err)
	defer func() { _ = resp.Body.Close() }()

	suite.Empty(suite.requests()[0].header.Get("Content-Type"))
}

func (suite *RequestSuite) TestContextResolverPlaysABareTrack() {
	const uri = "spotify:track:197PHOBtgwBTSky9oye0u9"
	suite.answerWith(func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"uri":"` + uri + `"}`))
	})

	r, err := spclient.NewContextResolver(suite.T().Context(), &librespot.NullLogger{}, suite.spclient, &connectpb.Context{Uri: uri})
	suite.Require().NoError(err)

	tracks, err := r.Page(suite.T().Context(), 0)
	suite.Require().NoError(err)
	suite.Require().Len(tracks, 1)
	suite.Equal(uri, tracks[0].Uri)
}

func (suite *RequestSuite) TestContextResolverRejectsAnEmptyCollection() {
	const uri = "spotify:album:2up3OPMp9Tb4dAKM2erWXQ"
	suite.answerWith(func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"uri":"` + uri + `","pages":[]}`))
	})

	_, err := spclient.NewContextResolver(suite.T().Context(), &librespot.NullLogger{}, suite.spclient, &connectpb.Context{Uri: uri})
	suite.Error(err)
}

func TestRequestSuite(t *testing.T) {
	suite.Run(t, new(RequestSuite))
}
