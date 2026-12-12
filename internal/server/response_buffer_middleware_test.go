package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestResponseBufferMiddleware(t *testing.T) {
	sendRequest := func(requestBody, responseBody string) *httptest.ResponseRecorder {
		middleware := WithResponseBufferMiddleware(4, 8, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(responseBody))
		}))

		req := httptest.NewRequest("POST", "http://app.example.com/somepath", strings.NewReader(requestBody))
		rec := httptest.NewRecorder()

		middleware.ServeHTTP(rec, req)
		return rec
	}

	t.Run("success", func(t *testing.T) {
		w := sendRequest("hello", "ok")

		assert.Equal(t, http.StatusOK, w.Result().StatusCode)
		assert.Equal(t, "ok", w.Body.String())
	})

	t.Run("response body too large", func(t *testing.T) {
		w := sendRequest("hello", "this response body is much too large")

		assert.Equal(t, http.StatusInternalServerError, w.Result().StatusCode)
	})
}

func TestResponseBufferMiddleware_BufferedResponsesIgnoreFlushes(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/somepath", nil)
	rec := httptest.NewRecorder()

	middleware := WithResponseBufferMiddleware(1024, 1024, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com", http.StatusFound)

		// Ensure this flush does not bypass the buffered response
		w.(http.Flusher).Flush()

		assert.False(t, rec.Flushed)
	}))

	middleware.ServeHTTP(rec, req)

	// Ensure the buffered response is what we received
	assert.Equal(t, http.StatusFound, rec.Result().StatusCode)
	assert.Contains(t, rec.Body.String(), "http://example.com")
}

func TestResponseBufferMiddleware_StreamingResponsesBypassBuffer(t *testing.T) {
	testCases := []struct {
		name          string
		contentType   string
		contentLength int64
		chunked       bool
		shouldBypass  bool
	}{
		{"text/event-stream bypasses buffer", "text/event-stream", 0, false, true},
		{"text/event-stream with charset bypasses buffer", "text/event-stream; charset=utf-8", 0, false, true},
		{"chunked plain text bypasses buffer", "text/plain", -1, true, true},
		{"chunked JSON bypasses buffer", "application/json", -1, true, true},
		{"chunked event stream bypasses buffer", "text/event-stream", -1, true, true},
		{"a body delimited by the connection closing bypasses buffer", "application/octet-stream", -1, false, true},
		{"a declared length is buffered", "text/plain", 100, false, false},
		{"a declared JSON length is buffered", "application/json", 50, false, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://app.example.com/somepath", nil)
			rec := httptest.NewRecorder()

			middleware := WithResponseBufferMiddleware(1024, 1024, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// What the proxy's ModifyResponse hook does with the upstream response,
				// before ReverseProxy strips its Transfer-Encoding.
				upstream := &http.Response{Request: r, ContentLength: tc.contentLength}
				if tc.chunked {
					upstream.TransferEncoding = []string{"chunked"}
				}
				recordResponseFraming(upstream)

				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("test data"))

				// A flush only reaches the client once the buffer is bypassed.
				w.(http.Flusher).Flush()
				assert.Equal(t, tc.shouldBypass, rec.Flushed)
			}))

			middleware.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Result().StatusCode)
			assert.Contains(t, rec.Body.String(), "test data")
		})
	}
}

func TestBufferedResponseWriter_ShouldSwitchToUnbuffered(t *testing.T) {
	testCases := []struct {
		name        string
		contentType string
		framing     responseFraming
		expected    bool
	}{
		{"text/event-stream switches", "text/event-stream", responseFraming{}, true},
		{"text/event-stream with charset switches", "text/event-stream; charset=utf-8", responseFraming{}, true},
		{"an unknown length switches", "text/plain", responseFraming{unknownLength: true}, true},
		{"an unknown length switches whatever the type", "application/json", responseFraming{unknownLength: true}, true},
		{"a known length does not switch", "text/plain", responseFraming{}, false},
		{"nothing at all does not switch", "", responseFraming{}, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			writer := &bufferedResponseWriter{
				ResponseWriter: httptest.NewRecorder(),
				statusCode:     http.StatusOK,
				framing:        tc.framing,
			}
			if tc.contentType != "" {
				writer.Header().Set("Content-Type", tc.contentType)
			}

			assert.Equal(t, tc.expected, writer.ShouldSwitchToUnbuffered())
		})
	}
}

// A stale Transfer-Encoding header proves nothing: ReverseProxy strips it before
// the buffer ever sees the headers, so only the recorded framing counts.
func TestBufferedResponseWriter_IgnoresTransferEncodingHeader(t *testing.T) {
	writer := &bufferedResponseWriter{ResponseWriter: httptest.NewRecorder(), statusCode: http.StatusOK}
	writer.Header().Set("Transfer-Encoding", "chunked")

	assert.False(t, writer.ShouldSwitchToUnbuffered())
}

func TestRecordResponseFraming_IgnoresUnbufferedRequests(t *testing.T) {
	res := &http.Response{Request: httptest.NewRequest(http.MethodGet, "/", nil), ContentLength: -1}

	assert.NotPanics(t, func() { recordResponseFraming(res) })
}
