package server

import (
	"errors"
	"log/slog"
	"net/http"
)

type RequestBufferMiddleware struct {
	maxMemBytes int64
	maxBytes    int64
	spool       *BufferSpool
	next        http.Handler
}

func WithRequestBufferMiddleware(maxMemBytes, maxBytes int64, next http.Handler) http.Handler {
	return &RequestBufferMiddleware{
		maxMemBytes: maxMemBytes,
		maxBytes:    maxBytes,
		next:        next,
	}
}

func (h *RequestBufferMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	requestBuffer, err := newBufferedReadCloser(r.Body, h.maxBytes, h.maxMemBytes, h.bufferSpool())
	if err != nil {
		if errors.Is(err, ErrMaximumSizeExceeded) {
			SetErrorResponse(w, r, http.StatusRequestEntityTooLarge, nil)
		} else if errors.Is(err, ErrBufferDiskLimitExceeded) {
			// The body may well be within the service's own limit; it is the
			// proxy that has no room for it right now. 413 is still what tells
			// the client this body was not accepted.
			slog.Warn("Request body exceeds the buffer disk limit", "path", r.URL.Path)
			SetErrorResponse(w, r, http.StatusRequestEntityTooLarge, nil)
		} else if isChunkedEncodingError(err) {
			slog.Info("Malformed chunked request", "path", r.URL.Path, "error", err)
			SetErrorResponse(w, r, http.StatusBadRequest, nil)
		} else {
			slog.Error("Error buffering request", "path", r.URL.Path, "error", err)
			SetErrorResponse(w, r, http.StatusInternalServerError, nil)
		}
		return
	}

	// The transport closes the body it sends, but a request that never reaches
	// it -- no healthy target, a deadline, an empty body it skips -- would keep
	// its spill file and its share of the disk limit. Close is idempotent.
	defer requestBuffer.Close()

	r.Body = requestBuffer
	h.next.ServeHTTP(w, r)
}

func (h *RequestBufferMiddleware) bufferSpool() *BufferSpool {
	if h.spool != nil {
		return h.spool
	}
	return currentBufferSpool()
}
