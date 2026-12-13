package server

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
)

// A constant, unlike the other keys: a constant converts to the interface that
// Value takes without allocating, and this lookup runs on every buffered
// response.
const contextKeyResponseFraming = contextKey("response-framing")

// responseFraming carries what the upstream said about the length of its body
// from the proxy's ModifyResponse hook to the buffer. The buffer cannot read it
// off the headers itself: ReverseProxy strips Transfer-Encoding, like every
// hop-by-hop header, before it writes them.
type responseFraming struct {
	unknownLength bool
}

// recordResponseFraming notes whether res arrived without a declared length. It
// does nothing for a request that is not being buffered.
func recordResponseFraming(res *http.Response) {
	framing, _ := res.Request.Context().Value(contextKeyResponseFraming).(*responseFraming)
	if framing == nil {
		return
	}

	framing.unknownLength = res.ContentLength < 0 || slices.Contains(res.TransferEncoding, "chunked")
}

type ResponseBufferMiddleware struct {
	maxMemBytes int64
	maxBytes    int64
	spool       *BufferSpool
	next        http.Handler
}

func WithResponseBufferMiddleware(maxMemBytes, maxBytes int64, next http.Handler) http.Handler {
	return &ResponseBufferMiddleware{
		maxMemBytes: maxMemBytes,
		maxBytes:    maxBytes,
		next:        next,
	}
}

func (h *ResponseBufferMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	responseBuffer := newBuffer(h.maxBytes, h.maxMemBytes, h.bufferSpool())
	responseWriter := &bufferedResponseWriter{ResponseWriter: w, statusCode: http.StatusOK, buffer: responseBuffer}
	defer responseBuffer.Close()

	// The writer's own field, so the proxy has somewhere to record the framing
	// without another allocation per response.
	r = r.WithContext(context.WithValue(r.Context(), contextKeyResponseFraming, &responseWriter.framing))

	h.next.ServeHTTP(responseWriter, r)

	err := responseWriter.Send()
	if err != nil {
		// A buffer that refused nothing failed while sending, with the headers
		// already out: either the client went away or the spill file failed to
		// read back. There is no error page left to render, and asking for one
		// would write a second header.
		if responseWriter.buffer.Err() == nil {
			if errors.Is(err, ErrBufferSpillRead) {
				slog.Error("Error reading back a buffered response", "path", r.URL.Path, "error", err)
			} else {
				slog.Info("Client went away during a buffered response", "path", r.URL.Path, "error", err)
			}
			return
		}

		discardRefusedResponseHeaders(w.Header())

		if errors.Is(err, ErrMaximumSizeExceeded) {
			slog.Info("Response exceeded max response limit", "path", r.URL.Path)
			SetErrorResponse(w, r, http.StatusInternalServerError, nil)
		} else if errors.Is(err, ErrBufferDiskLimitExceeded) {
			slog.Warn("Response exceeds the buffer disk limit", "path", r.URL.Path)
			SetErrorResponse(w, r, http.StatusInsufficientStorage, nil)
		} else {
			slog.Error("Error sending response", "path", r.URL.Path, "error", err)
			SetErrorResponse(w, r, http.StatusInternalServerError, nil)
		}
		return
	}
}

// refusedResponseHeaders describe the target's response, which the client will
// not get: its framing would truncate or garble the error page, and its
// validators and freshness would let a cache keep that page as the resource.
var refusedResponseHeaders = []string{
	"Content-Length",
	"Content-Encoding",
	"Content-Disposition",
	"Content-Range",
	"Accept-Ranges",
	"ETag",
	"Last-Modified",
	"Expires",
}

func discardRefusedResponseHeaders(header http.Header) {
	for _, name := range refusedResponseHeaders {
		header.Del(name)
	}

	// A 500 or 507 here is about this moment's limits, not the resource.
	header.Set("Cache-Control", "no-store")
}

func (h *ResponseBufferMiddleware) bufferSpool() *BufferSpool {
	if h.spool != nil {
		return h.spool
	}
	return currentBufferSpool()
}

type bufferedResponseWriter struct {
	http.ResponseWriter
	statusCode    int
	buffer        *Buffer
	framing       responseFraming
	hijacked      bool
	headerWritten bool
	bypass        bool
}

func (w *bufferedResponseWriter) Send() error {
	if err := w.buffer.Err(); err != nil {
		return err
	}

	if w.hijacked || w.bypass {
		return nil
	}

	if w.headerWritten {
		w.ResponseWriter.WriteHeader(w.statusCode)
	}

	return w.buffer.Send(w.ResponseWriter)
}

func (w *bufferedResponseWriter) Header() http.Header {
	return w.ResponseWriter.Header()
}

func (w *bufferedResponseWriter) WriteHeader(statusCode int) {
	if isInformational(statusCode) {
		// Nothing about the response is known yet, and the client is meant to
		// act on the hints while it waits, so they go out now.
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}

	if !w.headerWritten {
		w.statusCode = statusCode
		w.headerWritten = true

		if w.ShouldSwitchToUnbuffered() {
			w.SwitchToUnbuffered()
		}
	}
}

func (w *bufferedResponseWriter) ShouldSwitchToUnbuffered() bool {
	// Check for explicit streaming content types
	contentType, _, _ := strings.Cut(w.Header().Get("Content-Type"), ";")
	if contentType == "text/event-stream" {
		return true
	}

	// A body of unknown length -- chunked, or delimited by the connection
	// closing -- is one the app is producing as it goes: a streamed download,
	// NDJSON, a long poll. Holding it back until the end defeats it. A body
	// framed with a Content-Length stays buffered.
	return w.framing.unknownLength
}

func (w *bufferedResponseWriter) SwitchToUnbuffered() {
	_ = w.Send()
	w.bypass = true
}

func (w *bufferedResponseWriter) Write(data []byte) (int, error) {
	if w.bypass {
		return w.ResponseWriter.Write(data)
	}

	n, err := w.buffer.Write(data)
	if errors.Is(err, ErrMaximumSizeExceeded) || errors.Is(err, ErrBufferDiskLimitExceeded) {
		// Returning an error here will cause the ReverseProxy to panic. If the
		// error is that we're exceeding a limit, just pretend it was all fine.
		// We'll handle the condition when we send the buffer to the client.
		return len(data), nil
	}

	return n, err
}

func (w *bufferedResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := w.ResponseWriter.(http.Hijacker); ok {
		w.hijacked = true
		return hijacker.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (w *bufferedResponseWriter) Flush() {
	if w.bypass {
		flusher, ok := w.ResponseWriter.(http.Flusher)
		if ok {
			flusher.Flush()
		}
	}
}
