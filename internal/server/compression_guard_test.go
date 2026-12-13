package server

import (
	"bytes"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompressionMiddleware_JitterVariesTheLength(t *testing.T) {
	body := strings.Repeat("kamal-proxy ", 500)
	options := CompressionOptions{Encodings: defaultCompressionOptions.Encodings, Jitter: 32}

	for _, encoding := range []string{EncodingGzip, EncodingBrotli, EncodingZstd} {
		t.Run(encoding, func(t *testing.T) {
			lengths := map[int]bool{}
			for range 20 {
				w := runCompression(t, options, requestAccepting(encoding), func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/html")
					_, _ = io.WriteString(w, body)
				})

				require.Equal(t, encoding, w.Header().Get("Content-Encoding"))
				require.Equal(t, body, decompress(t, encoding, w.body.Bytes()))
				lengths[w.body.Len()] = true
			}

			assert.Greater(t, len(lengths), 1, "twenty responses all came out the same length")
		})
	}
}

func TestCompressionMiddleware_JitterIsOnByDefault(t *testing.T) {
	body := strings.Repeat("kamal-proxy ", 500)

	lengths := map[int]bool{}
	for range 20 {
		w := runCompression(t, CompressionOptions{Encodings: []string{EncodingGzip}}, requestAccepting(EncodingGzip), func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, body)
		})
		lengths[w.body.Len()] = true
	}

	assert.Greater(t, len(lengths), 1)
}

func TestCompressionMiddleware_JitterDisabledKeepsTheLength(t *testing.T) {
	body := strings.Repeat("kamal-proxy ", 500)
	options := CompressionOptions{Encodings: defaultCompressionOptions.Encodings, Jitter: CompressionJitterDisabled}

	for _, encoding := range []string{EncodingGzip, EncodingBrotli, EncodingZstd} {
		t.Run(encoding, func(t *testing.T) {
			lengths := map[int]bool{}
			for range 10 {
				w := runCompression(t, options, requestAccepting(encoding), func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/html")
					_, _ = io.WriteString(w, body)
				})
				lengths[w.body.Len()] = true
			}

			assert.Len(t, lengths, 1)
		})
	}
}

// Every padding length has to decode, not just the ones a few random draws
// happen to hit: a malformed brotli metadata block for one length would fail
// one response in thirty-three.
func TestCompressionPadding_EveryLengthDecodes(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	incompressible := make([]byte, 64*1024)
	for i := range incompressible {
		incompressible[i] = byte(random.IntN(256))
	}

	bodies := map[string][]byte{
		"empty":          nil,
		"short":          []byte("hello"),
		"repetitive":     bytes.Repeat([]byte("kamal-proxy "), 5000),
		"incompressible": incompressible,
	}

	for _, encoding := range []string{EncodingGzip, EncodingBrotli, EncodingZstd} {
		for name, body := range bodies {
			t.Run(encoding+"/"+name, func(t *testing.T) {
				for padding := 0; padding <= MaxCompressionJitter; padding++ {
					require.Equal(t, string(body), decompress(t, encoding, encodePadded(t, encoding, body, padding)), "padding %d", padding)
				}
			})
		}
	}
}

func TestCompressionPadding_AddsExactlyThePadding(t *testing.T) {
	body := bytes.Repeat([]byte("kamal-proxy "), 500)

	encodedLength := func(encoding string, padding int) int {
		var out bytes.Buffer
		encoder := acquireEncoder(encoding, &out)
		startPadding(encoding, encoder, padding)
		_, _ = encoder.Write(body)
		require.NoError(t, closePadded(encoding, encoder, &out, padding))
		releaseEncoder(encoding, encoder)
		return out.Len()
	}

	// gzip: the comment plus its terminating NUL. zstd: the 8-byte skippable
	// frame header plus the payload.
	for _, padding := range []int{1, 2, 31, 32, MaxCompressionJitter} {
		assert.Equal(t, encodedLength(EncodingGzip, 0)+padding+1, encodedLength(EncodingGzip, padding))
		assert.Equal(t, encodedLength(EncodingZstd, 0)+padding+8, encodedLength(EncodingZstd, padding))
	}

	// brotli: the padding goes after a Flush, whose own bytes do not depend on
	// the padding, so every length up to the maximum (one MSKIPBYTES byte) adds
	// exactly the padding plus the two-byte metadata header.
	flushed := encodedLength(EncodingBrotli, 1) - 1 - 2
	assert.Greater(t, flushed, encodedLength(EncodingBrotli, 0)-1)
	for _, padding := range []int{1, 2, 31, 32, MaxCompressionJitter} {
		assert.Len(t, brotliMetadataBlock(padding), padding+2)
		assert.Equal(t, flushed+padding+2, encodedLength(EncodingBrotli, padding))
	}
	assert.Len(t, brotliMetadataBlock(MaxCompressionJitter+1), MaxCompressionJitter+1+3)
}

// The gzip writer is pooled across services, so a comment one service set must
// not leak into the next response that wants none.
func TestCompressionPadding_GzipCommentDoesNotLeakThroughThePool(t *testing.T) {
	body := bytes.Repeat([]byte("kamal-proxy "), 500)

	var padded, plain bytes.Buffer
	encoder := acquireEncoder(EncodingGzip, &padded)
	startPadding(EncodingGzip, encoder, 32)
	_, _ = encoder.Write(body)
	require.NoError(t, closePadded(EncodingGzip, encoder, &padded, 32))
	releaseEncoder(EncodingGzip, encoder)

	encoder = acquireEncoder(EncodingGzip, &plain)
	startPadding(EncodingGzip, encoder, 0)
	_, _ = encoder.Write(body)
	require.NoError(t, closePadded(EncodingGzip, encoder, &plain, 0))
	releaseEncoder(EncodingGzip, encoder)

	assert.Equal(t, padded.Len()-33, plain.Len())
}

func TestCompressionMiddleware_JitterWithADeclaredLengthAndNoBody(t *testing.T) {
	options := CompressionOptions{Encodings: defaultCompressionOptions.Encodings, Jitter: 32}

	for _, encoding := range []string{EncodingGzip, EncodingBrotli, EncodingZstd} {
		t.Run(encoding, func(t *testing.T) {
			w := runCompression(t, options, requestAccepting(encoding), func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.Header().Set("Content-Length", "4096")
				w.WriteHeader(http.StatusOK)
			})

			require.Equal(t, encoding, w.Header().Get("Content-Encoding"))
			assert.Empty(t, decompress(t, encoding, w.body.Bytes()))
		})
	}
}

func TestCompressionMiddleware_DisableOnAuth(t *testing.T) {
	body := strings.Repeat("kamal-proxy ", 500)
	options := CompressionOptions{Encodings: []string{EncodingGzip}, DisableOnAuth: true}

	tests := []struct {
		name             string
		requestHeader    string
		responseHeader   string
		options          CompressionOptions
		expectCompressed bool
	}{
		{name: "anonymous request", options: options, expectCompressed: true},
		{name: "request with a cookie", requestHeader: "Cookie", options: options},
		{name: "request with authorization", requestHeader: "Authorization", options: options},
		{name: "request with a CSRF token", requestHeader: "X-Csrf-Token", options: options},
		{name: "response setting a cookie", responseHeader: "Set-Cookie", options: options},
		{name: "guard off compresses a cookie request", requestHeader: "Cookie", options: CompressionOptions{Encodings: []string{EncodingGzip}}, expectCompressed: true},
		{name: "guard off compresses a Set-Cookie response", responseHeader: "Set-Cookie", options: CompressionOptions{Encodings: []string{EncodingGzip}}, expectCompressed: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := requestAccepting(EncodingGzip)
			if tt.requestHeader != "" {
				req.Header.Set(tt.requestHeader, "secret")
			}

			w := runCompression(t, tt.options, req, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				if tt.responseHeader != "" {
					w.Header().Set(tt.responseHeader, "session=abc")
				}
				_, _ = io.WriteString(w, body)
			})

			if tt.expectCompressed {
				assert.Equal(t, EncodingGzip, w.Header().Get("Content-Encoding"))
				assert.Equal(t, body, decompress(t, EncodingGzip, w.body.Bytes()))
			} else {
				assert.Empty(t, w.Header().Get("Content-Encoding"))
				assert.Equal(t, body, w.body.String())
			}
		})
	}
}

func TestCompressionMiddleware_DisableOnAuthPassesEarlyHints(t *testing.T) {
	options := CompressionOptions{Encodings: []string{EncodingGzip}, DisableOnAuth: true}
	req := requestAccepting(EncodingGzip)
	req.Header.Set("Cookie", "session=abc")

	w := runCompression(t, options, req, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</app.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, strings.Repeat("kamal-proxy ", 500))
	})

	assert.Equal(t, []string{"header", "header", "write"}, w.events[:3])
	assert.Equal(t, http.StatusOK, w.status)
	assert.Empty(t, w.Header().Get("Content-Encoding"))
}

// Past the jitter maximum the tail paddings still have to be valid streams: a
// brotli metadata length over 255 takes a second MSKIPBYTES byte, and over
// 65535 a third.
func TestCompressionPadding_LongTailPaddingDecodes(t *testing.T) {
	body := bytes.Repeat([]byte("kamal-proxy "), 500)

	for _, encoding := range []string{EncodingBrotli, EncodingZstd} {
		for _, padding := range []int{257, 1024, 65535, 65536, 65537, 1 << 20} {
			assert.Equal(t, string(body), decompress(t, encoding, encodePadded(t, encoding, body, padding)), "%s padding %d", encoding, padding)
		}
	}
}

func encodePadded(t *testing.T, encoding string, body []byte, padding int) []byte {
	t.Helper()

	var out bytes.Buffer
	encoder := acquireEncoder(encoding, &out)
	startPadding(encoding, encoder, padding)
	_, err := encoder.Write(body)
	require.NoError(t, err)
	require.NoError(t, closePadded(encoding, encoder, &out, padding))
	releaseEncoder(encoding, encoder)

	return out.Bytes()
}

// A response the guard left uncompressed is still one whose representation
// depends on Accept-Encoding for other clients, so a cache in front must key
// on it the same as for any compressible response.
func TestCompressionMiddleware_DisableOnAuthStillVaries(t *testing.T) {
	options := CompressionOptions{Encodings: []string{EncodingGzip}, DisableOnAuth: true}
	req := requestAccepting(EncodingGzip)
	req.Header.Set("Authorization", "Bearer secret")

	w := runCompression(t, options, req, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, strings.Repeat("kamal-proxy ", 500))
	})

	assert.Empty(t, w.Header().Get("Content-Encoding"))
	assert.Equal(t, "Accept-Encoding", w.Header().Get("Vary"))
}

// A handler that writes nothing leaves the status to whoever is above it --
// the root error page renders a status the buffers only recorded. Committing a
// 200 here would turn that page into a 200.
func TestCompressionMiddleware_WritesNothingWhenTheHandlerWroteNothing(t *testing.T) {
	w := runCompression(t, defaultCompressionOptions, requestAccepting(EncodingGzip), func(w http.ResponseWriter, r *http.Request) {})

	assert.Empty(t, w.events)
}
