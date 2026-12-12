package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// streamDeadline bounds every wait in these tests. A fix that works delivers in
// milliseconds; the deadline only decides how long a broken one takes to fail.
const streamDeadline = 2 * time.Second

// testStreamingProxy deploys one service in front of handler and serves it over
// a real listener: only a real client can see a chunk arrive early, or see an
// interim response at all.
func testStreamingProxy(t *testing.T, options ServiceOptions, targetOptions TargetOptions, handler http.HandlerFunc) string {
	t.Helper()

	return testStreamingServer(t, options, targetOptions, false, handler).URL
}

// testStreamingServer is testStreamingProxy with the server itself. With http2
// set it speaks cleartext HTTP/2 only (TLS would be refused: the service has no
// certificate), and so does its Client.
func testStreamingServer(t *testing.T, options ServiceOptions, targetOptions TargetOptions, http2 bool, handler http.HandlerFunc) *httptest.Server {
	t.Helper()

	router := testRouter(t)
	if options.Cache.Enabled {
		router.SetCacheStore(testMemoryStore(t), CacheLeaseOptions{})
	}

	_, target := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == DefaultHealthCheckPath {
			return
		}
		handler(w, r)
	})

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders,
		options, targetOptions, defaultDeploymentOptions))

	server := httptest.NewUnstartedServer(testRoutedHandler(t, router))
	if http2 {
		server.Config.Protocols = &http.Protocols{}
		server.Config.Protocols.SetUnencryptedHTTP2(true)
	}
	server.Start()
	t.Cleanup(server.Close)

	if http2 {
		transport := server.Client().Transport.(*http.Transport)
		transport.Protocols = &http.Protocols{}
		transport.Protocols.SetUnencryptedHTTP2(true)
	}

	return server
}

// bufferedTargetOptions buffers responses the way dash deploys a target by
// default, with a memory buffer small enough that every body here spills.
func bufferedTargetOptions(maxResponseBodySize int64) TargetOptions {
	options := defaultTargetOptions
	options.BufferResponses = true
	options.MaxMemoryBufferSize = 16
	options.MaxResponseBodySize = maxResponseBodySize

	return options
}

// testGate holds the upstream handler until the test has seen what it is
// waiting for. Each test registers release as its last cleanup, so it runs
// before the servers close and a failing test never strands a handler.
func testGate() (<-chan struct{}, func()) {
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }

	return gate, release
}

func waitForGate(gate <-chan struct{}) {
	select {
	case <-gate:
	case <-time.After(2 * streamDeadline):
	}
}

func TestStreaming_UnknownLengthResponsesFlushThroughTheBuffer(t *testing.T) {
	secondChunk := "second\n"

	tests := []struct {
		name       string
		options    ServiceOptions
		accept     string
		firstChunk string
		encoding   string
	}{
		{"buffering only", defaultServiceOptions, "", "first\n", ""},
		{"compression, first chunk under the minimum", testCompressionOptions(EncodingGzip), "gzip", "first\n", ""},
		{"compression, first chunk over the minimum", testCompressionOptions(EncodingGzip), "gzip", strings.Repeat("first chunk\n", 200), EncodingGzip},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gate, release := testGate()

			url := testStreamingProxy(t, tc.options, bufferedTargetOptions(0), func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = io.WriteString(w, tc.firstChunk)
				w.(http.Flusher).Flush()

				waitForGate(gate)
				_, _ = io.WriteString(w, secondChunk)
			})
			t.Cleanup(release)

			req, err := http.NewRequest(http.MethodGet, url+"/stream", nil)
			require.NoError(t, err)
			if tc.accept != "" {
				req.Header.Set("Accept-Encoding", tc.accept)
			}

			var resp *http.Response
			var body io.Reader
			first := make([]byte, len(tc.firstChunk))
			read := make(chan error, 1)

			go func() {
				var err error
				resp, err = http.DefaultClient.Do(req)
				if err == nil {
					body = resp.Body
					if tc.encoding == EncodingGzip {
						body, err = gzip.NewReader(resp.Body)
					}
				}
				if err == nil {
					_, err = io.ReadFull(body, first)
				}
				read <- err
			}()

			select {
			case err := <-read:
				require.NoError(t, err)
			case <-time.After(streamDeadline):
				t.Fatal("the first chunk did not reach the client while the upstream was still streaming")
			}
			defer resp.Body.Close()

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, tc.encoding, resp.Header.Get("Content-Encoding"))
			assert.Equal(t, tc.firstChunk, string(first))

			release()

			rest, err := io.ReadAll(body)
			require.NoError(t, err)
			assert.Equal(t, secondChunk, string(rest))
		})
	}
}

func TestStreaming_OnlyKnownLengthResponsesAreBuffered(t *testing.T) {
	body := strings.Repeat("x", 128)

	tests := []struct {
		name           string
		declaredLength bool
		expectedStatus int
		expectedBody   string
	}{
		// Over max-response-body, a buffered body can only turn into a 500.
		{"a declared length is buffered", true, http.StatusInternalServerError, ""},
		// A streamed body is on its way before the cap could judge it.
		{"an unknown length streams", false, http.StatusOK, body},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			url := testStreamingProxy(t, defaultServiceOptions, bufferedTargetOptions(64), func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				if tc.declaredLength {
					w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				}
				_, _ = io.WriteString(w, body)
				// Without a declared length, net/http would still frame a body this
				// small with one; the flush is what makes it go out chunked.
				w.(http.Flusher).Flush()
			})

			resp, err := http.Get(url + "/download")
			require.NoError(t, err)
			defer resp.Body.Close()

			received, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			assert.Equal(t, tc.expectedStatus, resp.StatusCode)
			if tc.expectedBody != "" {
				assert.Equal(t, tc.expectedBody, string(received))
			}
		})
	}
}

func TestStreaming_EarlyHintsReachTheClientAheadOfTheResponse(t *testing.T) {
	interceptOptions := defaultServiceOptions
	interceptOptions.InterceptErrorStatuses = []int{http.StatusInternalServerError}

	tests := []struct {
		name          string
		options       ServiceOptions
		targetOptions TargetOptions
		accept        string
		finalStatus   int
		http2         bool
	}{
		{"buffering", defaultServiceOptions, bufferedTargetOptions(0), "", http.StatusNonAuthoritativeInfo, false},
		{"buffering to an HTTP/2 client", defaultServiceOptions, bufferedTargetOptions(0), "", http.StatusNonAuthoritativeInfo, true},
		{"no buffering", defaultServiceOptions, defaultTargetOptions, "", http.StatusNonAuthoritativeInfo, false},
		{"buffering and compression", testCompressionOptions(EncodingGzip), bufferedTargetOptions(0), "gzip", http.StatusNonAuthoritativeInfo, false},
		{"buffering and cache", cachedServiceOptions(), bufferedTargetOptions(0), "", http.StatusNonAuthoritativeInfo, false},
		{"buffering and error interception, passed", interceptOptions, bufferedTargetOptions(0), "", http.StatusNonAuthoritativeInfo, false},
		{"buffering and error interception, intercepted", interceptOptions, bufferedTargetOptions(0), "", http.StatusInternalServerError, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gate, release := testGate()

			server := testStreamingServer(t, tc.options, tc.targetOptions, tc.http2, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Link", "</a.css>; rel=preload")
				w.WriteHeader(http.StatusEarlyHints)
				// net/http keeps the header map across a 1xx, so the hint would
				// ride on the final response unless the handler drops it.
				w.Header().Del("Link")

				waitForGate(gate)

				w.Header().Set("Content-Type", "text/plain")
				w.Header().Set("Cache-Control", "public, max-age=60")
				// Not a 200: net/http turns a lost status into an implicit 200.
				w.WriteHeader(tc.finalStatus)
				_, _ = io.WriteString(w, "ok")
			})
			t.Cleanup(release)

			hints := make(chan http.Header, 4)
			trace := &httptrace.ClientTrace{
				Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
					if code == http.StatusEarlyHints {
						hints <- http.Header(header).Clone()
					}
					return nil
				},
			}

			client := server.Client()
			req, err := http.NewRequest(http.MethodGet, server.URL+"/page", nil)
			require.NoError(t, err)
			req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
			if tc.accept != "" {
				req.Header.Set("Accept-Encoding", tc.accept)
			}

			type result struct {
				resp *http.Response
				body string
				err  error
			}
			done := make(chan result, 1)
			go func() {
				resp, err := client.Do(req)
				if err != nil {
					done <- result{err: err}
					return
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				done <- result{resp: resp, body: string(body), err: err}
			}()

			select {
			case hint := <-hints:
				assert.Equal(t, "</a.css>; rel=preload", hint.Get("Link"))
			case <-time.After(streamDeadline):
				t.Fatal("the 103 did not reach the client while the upstream was still working")
			}

			release()

			var got result
			select {
			case got = <-done:
			case <-time.After(streamDeadline):
				t.Fatal("the final response never arrived")
			}
			require.NoError(t, got.err)

			assert.Equal(t, tc.finalStatus, got.resp.StatusCode)
			assert.Empty(t, got.resp.Header.Values("Link"), "the hint leaked into the final response")
			if tc.http2 {
				assert.Equal(t, 2, got.resp.ProtoMajor)
			}
			if tc.finalStatus == http.StatusInternalServerError {
				assert.Contains(t, got.body, "Internal Server Error", "the proxy's error page was not rendered")
				assert.NotContains(t, got.body, "ok")
				return
			}
			assert.Equal(t, "ok", got.body)

			if tc.options.Cache.Enabled {
				assert.Equal(t, cacheStatusMiss, got.resp.Header.Get("X-Cache"))

				cached, err := client.Get(server.URL + "/page")
				require.NoError(t, err)
				defer cached.Body.Close()
				cachedBody, err := io.ReadAll(cached.Body)
				require.NoError(t, err)

				assert.Equal(t, http.StatusNonAuthoritativeInfo, cached.StatusCode)
				assert.Equal(t, "ok", string(cachedBody))
				assert.Equal(t, cacheStatusHit, cached.Header.Get("X-Cache"))
				assert.Empty(t, cached.Header.Values("Link"), "the hint was stored with the entry")
			}
		})
	}
}
