package server

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/basecamp/kamal-proxy/internal/pages"
)

func TestBufferSpool_SharedLimitRefusesTheSecondSpill(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 10)

	first := newBuffer(0, 2, spool)
	defer first.Close()
	second := newBuffer(0, 2, spool)
	defer second.Close()

	// Two bytes in memory, eight on disk: the whole budget.
	_, err := first.Write([]byte("0123456789"))
	require.NoError(t, err)
	assert.Equal(t, int64(8), spool.Used())

	_, err = second.Write([]byte("0123456789"))
	require.ErrorIs(t, err, ErrBufferDiskLimitExceeded)
	require.ErrorIs(t, second.Err(), ErrBufferDiskLimitExceeded)
	assert.Equal(t, int64(8), spool.Used())

	// Sticky: a later write that would fit is refused too, so a body with a
	// hole in it never reaches the client.
	_, err = second.Write([]byte("x"))
	require.ErrorIs(t, err, ErrBufferDiskLimitExceeded)
}

func TestBufferSpool_CloseReleasesTheReservation(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 10)

	first := newBuffer(0, 2, spool)
	_, err := first.Write([]byte("0123456789"))
	require.NoError(t, err)
	require.NoError(t, first.Close())
	require.NoError(t, first.Close())
	assert.Equal(t, int64(0), spool.Used())

	second := newBuffer(0, 2, spool)
	defer second.Close()
	_, err = second.Write([]byte("0123456789"))
	require.NoError(t, err)
}

func TestBufferSpool_MemoryOnlyBuffersReserveNothing(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 1)

	buffer := newBuffer(0, 1024, spool)
	defer buffer.Close()

	_, err := buffer.Write([]byte(strings.Repeat("a", 1024)))
	require.NoError(t, err)
	assert.Equal(t, int64(0), spool.Used())
}

func TestBufferSpool_UnlimitedStillCounts(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 0)

	buffer := newBuffer(0, 2, spool)
	_, err := buffer.Write([]byte(strings.Repeat("a", 4096)))
	require.NoError(t, err)
	assert.Equal(t, int64(4094), spool.Used())

	require.NoError(t, buffer.Close())
	assert.Equal(t, int64(0), spool.Used())
}

func TestBufferSpool_SpillsIntoItsDirectory(t *testing.T) {
	dir := t.TempDir()
	spool := NewBufferSpool(dir, 0)

	buffer := newBuffer(0, 2, spool)
	_, err := buffer.Write([]byte("0123456789"))
	require.NoError(t, err)

	spills, err := filepath.Glob(filepath.Join(dir, "proxy-buffer-*"))
	require.NoError(t, err)
	assert.Len(t, spills, 1)

	var out strings.Builder
	require.NoError(t, buffer.Send(&out))
	assert.Equal(t, "0123456789", out.String())

	require.NoError(t, buffer.Close())
	spills, err = filepath.Glob(filepath.Join(dir, "proxy-buffer-*"))
	require.NoError(t, err)
	assert.Empty(t, spills)
}

func TestBufferSpool_ConcurrentReservationsNeverPassTheLimit(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 100)

	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buffer := newBuffer(0, 0, spool)
			_, _ = buffer.Write([]byte("0123456789"))
			assert.LessOrEqual(t, spool.Used(), int64(100))
			buffer.Close()
		}()
	}
	wg.Wait()

	assert.Equal(t, int64(0), spool.Used())
}

func TestBufferSpool_RemoveLeftovers(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "proxy-buffer-123"), []byte("orphan"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "proxy-buffer-456"), []byte("orphan"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated"), []byte("keep"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "proxy-buffer-dir"), 0o700))

	removed, err := NewBufferSpool(dir, 0).RemoveLeftovers()
	require.NoError(t, err)
	assert.Equal(t, 2, removed)

	assert.NoFileExists(t, filepath.Join(dir, "proxy-buffer-123"))
	assert.NoFileExists(t, filepath.Join(dir, "proxy-buffer-456"))
	assert.FileExists(t, filepath.Join(dir, "unrelated"))
	assert.DirExists(t, filepath.Join(dir, "proxy-buffer-dir"))
}

func TestConfigureBufferSpool(t *testing.T) {
	t.Cleanup(func() { activeBufferSpool.Store(nil) })

	dir := filepath.Join(t.TempDir(), "spool")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "proxy-buffer-orphan"), []byte("orphan"), 0o600))

	require.NoError(t, ConfigureBufferSpool(dir, 1024))

	assert.NoFileExists(t, filepath.Join(dir, "proxy-buffer-orphan"))
	assert.Equal(t, dir, currentBufferSpool().Dir())
	assert.Equal(t, int64(1024), currentBufferSpool().Limit())
}

func TestConfigureBufferSpool_CreatesTheDirectory(t *testing.T) {
	t.Cleanup(func() { activeBufferSpool.Store(nil) })

	dir := filepath.Join(t.TempDir(), "nested", "spool")
	require.NoError(t, ConfigureBufferSpool(dir, 0))
	assert.DirExists(t, dir)
}

func TestConfigureBufferSpool_RejectsANegativeLimit(t *testing.T) {
	t.Cleanup(func() { activeBufferSpool.Store(nil) })

	require.Error(t, ConfigureBufferSpool(t.TempDir(), -1))
}

func TestConfigureBufferSpool_DefaultsToTheTempDir(t *testing.T) {
	t.Cleanup(func() { activeBufferSpool.Store(nil) })

	require.NoError(t, ConfigureBufferSpool("", 0))
	assert.Equal(t, os.TempDir(), currentBufferSpool().Dir())
}

func TestRequestBufferMiddleware_DiskLimitIs413(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 4)
	called := false

	middleware := &RequestBufferMiddleware{maxMemBytes: 2, spool: spool, next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})}

	req := httptest.NewRequest(http.MethodPost, "http://app.example.com/", strings.NewReader("this body cannot be spooled"))
	rec := httptest.NewRecorder()
	middleware.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	assert.False(t, called)
	assert.Equal(t, int64(0), spool.Used())
}

// A handler that never reads the body (no target, a deadline) still leaves the
// buffer behind; the middleware closes it so the reservation and the file go.
func TestRequestBufferMiddleware_ReleasesAnUnreadBody(t *testing.T) {
	dir := t.TempDir()
	spool := NewBufferSpool(dir, 1024)

	middleware := &RequestBufferMiddleware{maxMemBytes: 2, spool: spool, next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, int64(17), spool.Used())
		w.WriteHeader(http.StatusServiceUnavailable)
	})}

	req := httptest.NewRequest(http.MethodPost, "http://app.example.com/", strings.NewReader("a spilled body here"))
	middleware.ServeHTTP(httptest.NewRecorder(), req)

	assert.Equal(t, int64(0), spool.Used())
	spills, err := filepath.Glob(filepath.Join(dir, "proxy-buffer-*"))
	require.NoError(t, err)
	assert.Empty(t, spills)
}

func TestRequestBufferMiddleware_ReadsTheSpooledBody(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 1024)
	var received string

	middleware := &RequestBufferMiddleware{maxMemBytes: 2, spool: spool, next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = string(body)
	})}

	req := httptest.NewRequest(http.MethodPost, "http://app.example.com/", strings.NewReader("a spilled body here"))
	middleware.ServeHTTP(httptest.NewRecorder(), req)

	assert.Equal(t, "a spilled body here", received)
}

func TestResponseBufferMiddleware_DiskLimitIs507(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 4)

	middleware := &ResponseBufferMiddleware{maxMemBytes: 2, spool: spool, next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "33")
		w.WriteHeader(http.StatusOK)
		// Each write must look like it succeeded: an error here would make
		// ReverseProxy abort the connection instead of answering.
		n, err := w.Write([]byte("this response cannot be spooled"))
		assert.NoError(t, err)
		assert.Equal(t, 31, n)
		_, err = w.Write([]byte("!!"))
		assert.NoError(t, err)
	})}

	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	rec := httptest.NewRecorder()
	middleware.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusInsufficientStorage, rec.Code)
	assert.NotContains(t, rec.Body.String(), "spooled")
	assert.Equal(t, int64(0), spool.Used())
}

// The buffers only record the error status; the root error page above the
// router renders it. A compressing service sits in between and must not have
// committed a 200 by then.
func TestBufferSpool_LimitStatusSurvivesCompressionAndErrorPages(t *testing.T) {
	compression := CompressionOptions{Encodings: []string{EncodingGzip}}

	tests := []struct {
		name     string
		buffer   func(spool *BufferSpool, next http.Handler) http.Handler
		body     string
		expected int
	}{
		{
			name: "request over the disk limit",
			buffer: func(spool *BufferSpool, next http.Handler) http.Handler {
				return &RequestBufferMiddleware{maxMemBytes: 2, spool: spool, next: next}
			},
			body:     strings.Repeat("a", 64),
			expected: http.StatusRequestEntityTooLarge,
		},
		{
			name: "response over the disk limit",
			buffer: func(spool *BufferSpool, next http.Handler) http.Handler {
				return &ResponseBufferMiddleware{maxMemBytes: 2, spool: spool, next: next}
			},
			expected: http.StatusInsufficientStorage,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spool := NewBufferSpool(t.TempDir(), 16)
			target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.Header().Set("Content-Length", "64")
				_, _ = io.WriteString(w, strings.Repeat("b", 64))
			})

			handler, err := WithErrorPageMiddleware(pages.DefaultErrorPages, true,
				WithCompressionMiddleware(compression, tt.buffer(spool, target)))
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "http://app.example.com/", strings.NewReader(tt.body))
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			assert.Equal(t, tt.expected, rec.Code)
			assert.Contains(t, rec.Body.String(), strconv.Itoa(tt.expected))
		})
	}
}

func TestConfigureBufferSpool_RefusesAnUnwritableDirectory(t *testing.T) {
	t.Cleanup(func() { activeBufferSpool.Store(nil) })

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if probe, err := os.CreateTemp(dir, "probe"); err == nil {
		probe.Close()
		os.Remove(probe.Name())
		t.Skip("running as a user that can write anywhere")
	}

	require.ErrorContains(t, ConfigureBufferSpool(dir, 0), "not writable")
	assert.Nil(t, activeBufferSpool.Load())
}

func TestConfigureBufferSpool_LeavesNoProbeBehind(t *testing.T) {
	t.Cleanup(func() { activeBufferSpool.Store(nil) })

	dir := t.TempDir()
	require.NoError(t, ConfigureBufferSpool(dir, 0))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestBufferSpool_RemoveLeftoversInADirectoryWithGlobCharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "[spool]")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "proxy-buffer-1"), []byte("orphan"), 0o600))

	removed, err := NewBufferSpool(dir, 0).RemoveLeftovers()
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	assert.NoFileExists(t, filepath.Join(dir, "proxy-buffer-1"))
}

// A leftover the proxy cannot delete (another user's, in a shared temp
// directory) is logged and skipped: it must not keep the proxy from starting.
func TestBufferSpool_RemoveLeftoversSkipsWhatItCannotDelete(t *testing.T) {
	dir := t.TempDir()
	readOnly := filepath.Join(dir, "ro")
	require.NoError(t, os.Mkdir(readOnly, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(readOnly, "proxy-buffer-1"), []byte("orphan"), 0o600))
	require.NoError(t, os.Chmod(readOnly, 0o500))
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })

	if err := os.Remove(filepath.Join(readOnly, "proxy-buffer-1")); err == nil {
		t.Skip("running as a user that can delete anything")
	}

	removed, err := NewBufferSpool(readOnly, 0).RemoveLeftovers()
	require.NoError(t, err)
	assert.Equal(t, 0, removed)
}

func TestBuffer_FailedSpillIsSticky(t *testing.T) {
	spool := NewBufferSpool(filepath.Join(t.TempDir(), "missing"), 0)

	buffer := newBuffer(0, 2, spool)
	_, err := buffer.Write([]byte("0123456789"))
	require.Error(t, err)

	_, err = buffer.Write([]byte("0123456789"))
	require.Error(t, err)
	assert.Equal(t, int64(8), spool.Used(), "a retried write must not reserve again")

	require.NoError(t, buffer.Close())
	assert.Equal(t, int64(0), spool.Used())
}

// Without --buffer-dir the spool is the system temp directory, which a
// read-only root filesystem leaves unwritable. A proxy whose services may never
// spill must still start; only a directory the operator named is required.
func TestConfigureBufferSpool_UnwritableDefaultOnlyWarns(t *testing.T) {
	t.Cleanup(func() { activeBufferSpool.Store(nil) })

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	t.Setenv("TMPDIR", dir)

	if probe, err := os.CreateTemp(dir, "probe"); err == nil {
		probe.Close()
		os.Remove(probe.Name())
		t.Skip("running as a user that can write anywhere")
	}

	require.NoError(t, ConfigureBufferSpool("", 0))
	assert.Equal(t, dir, currentBufferSpool().Dir())
}

func TestConfigureBufferSpool_MissingDefaultOnlyWarns(t *testing.T) {
	t.Cleanup(func() { activeBufferSpool.Store(nil) })

	parent := t.TempDir()
	require.NoError(t, os.Chmod(parent, 0o500))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	t.Setenv("TMPDIR", filepath.Join(parent, "missing"))

	if err := os.Mkdir(filepath.Join(parent, "probe"), 0o700); err == nil {
		t.Skip("running as a user that can write anywhere")
	}

	require.NoError(t, ConfigureBufferSpool("", 0))
}

// The error page renders a short, uncompressed body: the target's framing
// headers must not survive onto it, or the client reads a truncated page or
// tries to decode HTML as gzip.
func TestResponseBufferMiddleware_ErrorDropsTheTargetsFraming(t *testing.T) {
	tests := []struct {
		name     string
		maxBytes int64
		limit    int64
		expected int
	}{
		{name: "over max-response-body", maxBytes: 8, expected: http.StatusInternalServerError},
		{name: "over the disk limit", limit: 4, expected: http.StatusInsufficientStorage},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spool := NewBufferSpool(t.TempDir(), tt.limit)
			target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "64")
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				w.Header().Set("Expires", "Thu, 01 Dec 2099 16:00:00 GMT")
				w.Header().Set("ETag", `"abc"`)
				w.Header().Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT")
				w.Header().Set("Content-Disposition", "attachment; filename=report.csv")
				w.Header().Set("Accept-Ranges", "bytes")
				_, _ = io.WriteString(w, strings.Repeat("b", 64))
			})

			handler, err := WithErrorPageMiddleware(pages.DefaultErrorPages, true,
				&ResponseBufferMiddleware{maxMemBytes: 2, maxBytes: tt.maxBytes, spool: spool, next: target})
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil))

			assert.Equal(t, tt.expected, rec.Code)
			// Nor its validators and freshness: a 507 is transient, and a cache
			// downstream must not keep the error page for the asset's lifetime.
			for _, name := range []string{"Content-Length", "Content-Encoding", "Expires", "ETag", "Last-Modified", "Content-Disposition", "Accept-Ranges"} {
				assert.Empty(t, rec.Header().Get(name), name)
			}
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		})
	}
}

func TestBuffer_ZeroValueSpillsAndCloses(t *testing.T) {
	var buffer Buffer

	_, err := buffer.Write([]byte("0123456789"))
	require.NoError(t, err)

	var out strings.Builder
	require.NoError(t, buffer.Send(&out))
	assert.Equal(t, "0123456789", out.String())
	require.NoError(t, buffer.Close())
}

// The cache sits above the target's buffer. A response the buffer refused was
// never written -- only its status recorded for the error page -- so the cache
// must neither commit a 200 for it nor store the nothing it saw.
func TestBufferSpool_LimitStatusSurvivesTheCache(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 4)
	target := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "64")
		_, _ = io.WriteString(w, strings.Repeat("b", 64))
	}

	cache, reached := testCacheHandler(t, CacheOptions{Enabled: true}, func(w http.ResponseWriter, r *http.Request) {
		(&ResponseBufferMiddleware{maxMemBytes: 2, spool: spool, next: http.HandlerFunc(target)}).ServeHTTP(w, r)
	})
	handler, err := WithErrorPageMiddleware(pages.DefaultErrorPages, true, cache)
	require.NoError(t, err)

	for range 2 {
		rec := getCached(handler, "http://app.example.com/report")
		assert.Equal(t, http.StatusInsufficientStorage, rec.Code)
		assert.NotEqual(t, cacheStatusHit, rec.Header().Get("X-Cache"))
	}
	assert.Equal(t, int64(2), reached.Load(), "nothing may be stored from a response that was never written")
}

// failingClientWriter is a client that hangs up after failAfter bytes.
type failingClientWriter struct {
	header    http.Header
	written   int
	failAfter int
	headers   int
}

func (w *failingClientWriter) Header() http.Header { return w.header }
func (w *failingClientWriter) WriteHeader(int)     { w.headers++ }
func (w *failingClientWriter) Write(p []byte) (int, error) {
	if w.written+len(p) > w.failAfter {
		return 0, errors.New("write: broken pipe")
	}
	w.written += len(p)
	return len(p), nil
}

// A client that hangs up halfway through a spilled response must not leave the
// half it got behind as the cached resource.
func TestBufferSpool_ClientHangupMidSendIsNotCached(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 0)
	body := strings.Repeat("b", 200000)
	target := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = io.WriteString(w, body)
	}

	cache, reached := testCacheHandler(t, CacheOptions{Enabled: true}, func(w http.ResponseWriter, r *http.Request) {
		(&ResponseBufferMiddleware{maxMemBytes: 1024, spool: spool, next: http.HandlerFunc(target)}).ServeHTTP(w, r)
	})

	first := &failingClientWriter{header: http.Header{}, failAfter: 50000}
	cache.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "http://app.example.com/asset.js", nil))

	second := getCached(cache, "http://app.example.com/asset.js")
	assert.Equal(t, len(body), second.Body.Len())
	assert.Equal(t, cacheStatusMiss, second.Header().Get("X-Cache"))
	assert.Equal(t, int64(2), reached.Load())
}

// Once the headers are out, a failed send is a client that went away: there
// is no error page left to render, and asking for one writes a second header.
func TestResponseBufferMiddleware_FailedSendAfterTheHeaderRecordsNoError(t *testing.T) {
	spool := NewBufferSpool(t.TempDir(), 0)
	target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK) // as ReverseProxy always does
		_, _ = io.WriteString(w, strings.Repeat("b", 4096))
	})

	handler, err := WithErrorPageMiddleware(pages.DefaultErrorPages, true,
		&ResponseBufferMiddleware{maxMemBytes: 1024, spool: spool, next: target})
	require.NoError(t, err)

	client := &failingClientWriter{header: http.Header{}, failAfter: 100}
	handler.ServeHTTP(client, httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil))

	assert.Equal(t, 1, client.headers)
}

func TestResponseBufferMiddleware_ErrorDropsContentRange(t *testing.T) {
	header := http.Header{}
	header.Set("Content-Range", "bytes 0-63/128")
	discardRefusedResponseHeaders(header)
	assert.Empty(t, header.Get("Content-Range"))
}

// A spill that cannot be read back is the proxy's fault, not the client's:
// Send says which it was, so the log can.
func TestBuffer_SendReportsASpillReadFailure(t *testing.T) {
	buffer := newBuffer(0, 2, NewBufferSpool(t.TempDir(), 0))
	defer buffer.Close()

	_, err := buffer.Write([]byte("0123456789"))
	require.NoError(t, err)
	require.NoError(t, buffer.diskBuffer.Close())

	err = buffer.Send(io.Discard)
	require.ErrorIs(t, err, ErrBufferSpillRead)
}

func TestBuffer_SendReportsAClientWriteFailureAsItIs(t *testing.T) {
	buffer := newBuffer(0, 2, NewBufferSpool(t.TempDir(), 0))
	defer buffer.Close()

	_, err := buffer.Write([]byte("0123456789"))
	require.NoError(t, err)

	err = buffer.Send(&failingClientWriter{header: http.Header{}, failAfter: 0})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrBufferSpillRead)
}

type countingWriter struct{ writes int }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	return len(p), nil
}

// An in-memory body goes out in one write, through bytes.Buffer's WriteTo,
// with no copy buffer allocated: this runs for every buffered response.
func TestBuffer_SendWritesAnInMemoryBodyInOneWrite(t *testing.T) {
	buffer := newBuffer(0, 1<<20, NewBufferSpool(t.TempDir(), 0))
	defer buffer.Close()

	_, err := buffer.Write(make([]byte, 100*1024))
	require.NoError(t, err)

	out := &countingWriter{}
	require.NoError(t, buffer.Send(out))
	assert.Equal(t, 1, out.writes)
}
