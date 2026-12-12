package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// The whole trip through a target: claim, proxy over loopback, release. The
// request carries a logging context, as every request behind the server does.
func BenchmarkTarget_SendRequest(b *testing.B) {
	target := testTarget(b, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	b.ReportAllocs()

	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		ctx := context.WithValue(req.Context(), contextKeyRequestContext, &loggingRequestContext{Service: "service1"})

		claimed, err := target.StartRequest(req.WithContext(ctx))
		require.NoError(b, err)

		target.SendRequest(httptest.NewRecorder(), claimed)
	}
}

// The same trip with response buffering on, as dash deploys by default: the
// buffer middleware and the ModifyResponse hook both sit on this path.
func BenchmarkTarget_SendRequestBuffered(b *testing.B) {
	options := defaultTargetOptions
	options.BufferResponses = true
	options.MaxMemoryBufferSize = DefaultMaxMemoryBufferSize

	target := testTargetWithOptions(b, options, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})

	b.ReportAllocs()

	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		ctx := context.WithValue(req.Context(), contextKeyRequestContext, &loggingRequestContext{Service: "service1"})

		claimed, err := target.StartRequest(req.WithContext(ctx))
		require.NoError(b, err)

		target.SendRequest(httptest.NewRecorder(), claimed)
	}
}
