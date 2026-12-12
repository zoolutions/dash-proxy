package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statusSpy is the client end of a writer chain: it records every status that
// reaches it, with the headers that went out on each, which a ResponseRecorder
// cannot -- it keeps only the first status and treats a 1xx as final.
type statusSpy struct {
	header   http.Header
	statuses []int
	sent     []http.Header
	body     []byte
}

func newStatusSpy() *statusSpy {
	return &statusSpy{header: http.Header{}}
}

func (s *statusSpy) Header() http.Header { return s.header }

func (s *statusSpy) WriteHeader(statusCode int) {
	s.statuses = append(s.statuses, statusCode)
	s.sent = append(s.sent, s.header.Clone())
}

func (s *statusSpy) Write(data []byte) (int, error) {
	if len(s.statuses) == 0 || isInformational(s.statuses[len(s.statuses)-1]) {
		s.WriteHeader(http.StatusOK)
	}
	s.body = append(s.body, data...)
	return len(data), nil
}

func (s *statusSpy) Flush() {}

// earlyHintsHandler answers the way ReverseProxy relays an upstream's 103: the
// hint headers go on the map, the 103 is written, the map is cleared, and then
// the real response follows.
func earlyHintsHandler(finalStatus int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</a.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")

		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.WriteHeader(finalStatus)
		_, _ = io.WriteString(w, "ok")
	}
}

func TestIsInformational(t *testing.T) {
	assert.True(t, isInformational(http.StatusContinue))
	assert.True(t, isInformational(http.StatusEarlyHints))
	assert.True(t, isInformational(199))
	assert.False(t, isInformational(http.StatusSwitchingProtocols), "101 ends the exchange, so it is final")
	assert.False(t, isInformational(http.StatusOK))
	assert.False(t, isInformational(99))
}

// Every writer between ReverseProxy and the client must hand a 1xx straight on
// and still treat the status after it as the response.
func TestInterimResponses_PassThroughEveryWriter(t *testing.T) {
	tests := []struct {
		name string
		wrap func(spy *statusSpy, handler http.Handler) func()
	}{
		{"response buffer", func(spy *statusSpy, handler http.Handler) func() {
			middleware := WithResponseBufferMiddleware(1024, 0, handler)
			return func() { middleware.ServeHTTP(spy, httptest.NewRequest(http.MethodGet, "/", nil)) }
		}},
		{"compression", func(spy *statusSpy, handler http.Handler) func() {
			middleware := WithCompressionMiddleware(CompressionOptions{Encodings: []string{EncodingGzip}}, handler)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			return func() { middleware.ServeHTTP(spy, req) }
		}},
		{"cache", func(spy *statusSpy, handler http.Handler) func() {
			writer := &cachingResponseWriter{ResponseWriter: spy, options: CacheOptions{Enabled: true}, cacheStatus: cacheStatusMiss, bodyExpected: true}
			return func() {
				handler.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "/", nil))
				writer.finish()
			}
		}},
		{"error intercept", func(spy *statusSpy, handler http.Handler) func() {
			middleware := WithErrorInterceptMiddleware([]int{http.StatusInternalServerError}, handler)
			return func() { middleware.ServeHTTP(spy, httptest.NewRequest(http.MethodGet, "/", nil)) }
		}},
		{"request deadline", func(spy *statusSpy, handler http.Handler) func() {
			middleware := WithRequestDeadlineMiddleware(time.Minute, nil, handler)
			return func() { middleware.ServeHTTP(spy, httptest.NewRequest(http.MethodGet, "/", nil)) }
		}},
		{"load balancer", func(spy *statusSpy, handler http.Handler) func() {
			writer := newLoadBalancerReponseWriter(spy, time.Minute)
			return func() { handler.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "/", nil)) }
		}},
		{"session affinity", func(spy *statusSpy, handler http.Handler) func() {
			writer := &sessionAffinityWriter{ResponseWriter: spy, cookie: &http.Cookie{Name: "pin", Value: "a"}}
			return func() { handler.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "/", nil)) }
		}},
		{"target", func(spy *statusSpy, handler http.Handler) func() {
			writer := newTargetResponseWriter(spy, &inflightRequest{}, nil)
			return func() { handler.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "/", nil)) }
		}},
		{"logger", func(spy *statusSpy, handler http.Handler) func() {
			writer := newLoggerResponseWriter(spy)
			return func() {
				handler.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "/", nil))
				assert.Equal(t, http.StatusNonAuthoritativeInfo, writer.statusCode)
			}
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spy := newStatusSpy()
			tc.wrap(spy, earlyHintsHandler(http.StatusNonAuthoritativeInfo))()

			require.Equal(t, []int{http.StatusEarlyHints, http.StatusNonAuthoritativeInfo}, spy.statuses)
			assert.Equal(t, "</a.css>; rel=preload", spy.sent[0].Get("Link"))
			assert.Empty(t, spy.sent[1].Values("Link"), "the hint leaked into the final response")
			assert.Equal(t, "ok", string(spy.body))
		})
	}
}

func TestInterimResponses_LeaveCookiesForTheFinalResponse(t *testing.T) {
	tests := []struct {
		name string
		wrap func(spy *statusSpy) http.ResponseWriter
	}{
		{"load balancer writer affinity", func(spy *statusSpy) http.ResponseWriter {
			return newLoadBalancerReponseWriter(spy, time.Minute)
		}},
		{"session affinity pin", func(spy *statusSpy) http.ResponseWriter {
			return &sessionAffinityWriter{ResponseWriter: spy, cookie: &http.Cookie{Name: "pin", Value: "a"}}
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spy := newStatusSpy()
			earlyHintsHandler(http.StatusOK)(tc.wrap(spy), httptest.NewRequest(http.MethodGet, "/", nil))

			require.Len(t, spy.sent, 2)
			assert.Empty(t, spy.sent[0].Values("Set-Cookie"), "a cookie went out on the 103")
			assert.Len(t, spy.sent[1].Values("Set-Cookie"), 1)
		})
	}
}

func TestInterimResponses_DoNotHideAnInterceptedStatus(t *testing.T) {
	spy := newStatusSpy()
	middleware := WithErrorInterceptMiddleware([]int{http.StatusInternalServerError}, earlyHintsHandler(http.StatusInternalServerError))

	middleware.ServeHTTP(spy, httptest.NewRequest(http.MethodGet, "/", nil))

	require.Equal(t, []int{http.StatusEarlyHints, http.StatusInternalServerError}, spy.statuses)
	assert.NotEqual(t, "ok", string(spy.body), "the target's error body reached the client")
}

func TestInterimResponses_DoNotHideAnEventStreamFromTheDeadline(t *testing.T) {
	stopped := false
	writer := &deadlineResponseWriter{ResponseWriter: newStatusSpy(), stopDeadline: func() { stopped = true }}

	writer.WriteHeader(http.StatusEarlyHints)
	assert.False(t, stopped)

	writer.Header().Set("Content-Type", "text/event-stream")
	writer.WriteHeader(http.StatusOK)
	assert.True(t, stopped)
}

func TestInterimResponses_AreNotCached(t *testing.T) {
	writer := &cachingResponseWriter{ResponseWriter: newStatusSpy(), options: CacheOptions{Enabled: true}, cacheStatus: cacheStatusMiss, bodyExpected: true}

	earlyHintsHandler(http.StatusOK)(writer, httptest.NewRequest(http.MethodGet, "/page", nil))
	writer.finish()

	assert.Equal(t, cacheRefusalNone, writer.refusal)
	entry := writer.entry("service1", "key", httptest.NewRequest(http.MethodGet, "/page", nil), time.Now())
	require.NotNil(t, entry)
	assert.Equal(t, http.StatusOK, entry.StatusCode)
	assert.Empty(t, entry.Header.Values("Link"))
	assert.Equal(t, "ok", string(entry.Body))
}
