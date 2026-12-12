package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
