package server

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
)

// A buffered body that outgrows its memory allowance spills to a file. The
// spool is where those files go and how many bytes they may hold between them,
// across every service: per-request limits alone let enough concurrent large
// uploads fill the disk the proxy runs on.

const bufferSpillPrefix = "proxy-buffer-"

var ErrBufferDiskLimitExceeded = errors.New("buffer disk limit exceeded")

type BufferSpool struct {
	dir   string
	limit int64
	used  atomic.Int64
}

// NewBufferSpool spools into dir (the system temp directory when empty) and
// holds at most limit bytes on disk across every buffer using it; zero means
// no limit.
func NewBufferSpool(dir string, limit int64) *BufferSpool {
	return &BufferSpool{dir: cmp.Or(dir, os.TempDir()), limit: limit}
}

// ConfigureBufferSpool replaces the process-wide spool every buffering
// middleware uses. It creates the directory and clears any spill files a
// crashed proxy left in it.
//
// Removing a file another live proxy still has open -- an overlapping
// generation during a --reuse-port handoff -- does not break it: the open
// descriptor keeps reading, and only its own later removal finds nothing.
func ConfigureBufferSpool(dir string, limit int64) error {
	if limit < 0 {
		return fmt.Errorf("buffer-disk-limit cannot be negative, got %d", limit)
	}

	spool := NewBufferSpool(dir, limit)
	if err := os.MkdirAll(spool.dir, 0o700); err != nil {
		return fmt.Errorf("unable to create buffer directory %s: %w", spool.dir, err)
	}

	removed, err := spool.RemoveLeftovers()
	if err != nil {
		return fmt.Errorf("unable to clear buffer directory %s: %w", spool.dir, err)
	}
	if removed > 0 {
		slog.Info("Removed leftover buffer spill files", "dir", spool.dir, "count", removed)
	}

	activeBufferSpool.Store(spool)
	return nil
}

func (s *BufferSpool) Dir() string {
	return s.dir
}

func (s *BufferSpool) Limit() int64 {
	return s.limit
}

// Used is the number of bytes reserved by spill files that are still open.
func (s *BufferSpool) Used() int64 {
	return s.used.Load()
}

// RemoveLeftovers deletes the spill files in the spool directory, returning how
// many it removed. Only regular files carrying the spill prefix are touched.
func (s *BufferSpool) RemoveLeftovers() (int, error) {
	matches, err := filepath.Glob(filepath.Join(s.dir, bufferSpillPrefix+"*"))
	if err != nil {
		return 0, err
	}

	removed := 0
	for _, path := range matches {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}

		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		removed++
	}

	return removed, nil
}

// Private

var (
	activeBufferSpool  atomic.Pointer[BufferSpool]
	defaultBufferSpool = NewBufferSpool("", 0)
)

// currentBufferSpool is read per request rather than captured when a target is
// built, because targets restored from state exist before the spool is
// configured.
func currentBufferSpool() *BufferSpool {
	if spool := activeBufferSpool.Load(); spool != nil {
		return spool
	}
	return defaultBufferSpool
}

func (s *BufferSpool) reserve(n int64) bool {
	if s.limit <= 0 {
		s.used.Add(n)
		return true
	}

	for {
		used := s.used.Load()
		if used+n > s.limit {
			return false
		}
		if s.used.CompareAndSwap(used, used+n) {
			return true
		}
	}
}

func (s *BufferSpool) release(n int64) {
	s.used.Add(-n)
}

func (s *BufferSpool) createSpill() (*os.File, error) {
	return os.CreateTemp(s.dir, bufferSpillPrefix)
}
