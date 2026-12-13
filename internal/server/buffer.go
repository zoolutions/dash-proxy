package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
)

var (
	ErrMaximumSizeExceeded = errors.New("maximum size exceeded")
	ErrWriteAfterRead      = errors.New("write after read")
)

type Buffer struct {
	maxBytes    int64
	maxMemBytes int64
	spool       *BufferSpool

	memoryBuffer     bytes.Buffer
	memBytesWritten  int64
	diskBuffer       *os.File
	diskBytesWritten int64
	diskReserved     int64
	err              error
	reader           io.Reader
	spillReader      *readErrorRecorder
	closeOnce        sync.Once
}

func NewBufferedReadCloser(r io.ReadCloser, maxBytes, maxMemBytes int64) (io.ReadCloser, error) {
	buf, err := newBufferedReadCloser(r, maxBytes, maxMemBytes, currentBufferSpool())
	if err != nil {
		return nil, err
	}
	return buf, nil
}

func NewBufferedWriteCloser(maxBytes, maxMemBytes int64) *Buffer {
	return newBuffer(maxBytes, maxMemBytes, currentBufferSpool())
}

func newBuffer(maxBytes, maxMemBytes int64, spool *BufferSpool) *Buffer {
	return &Buffer{
		maxBytes:    maxBytes,
		maxMemBytes: maxMemBytes,
		spool:       spool,
	}
}

func newBufferedReadCloser(r io.ReadCloser, maxBytes, maxMemBytes int64, spool *BufferSpool) (*Buffer, error) {
	buf := newBuffer(maxBytes, maxMemBytes, spool)

	_, err := io.Copy(buf, r)
	if err != nil {
		buf.Close()
		return nil, err
	}

	return buf, nil
}

func (b *Buffer) Write(p []byte) (int, error) {
	if b.reader != nil {
		return 0, ErrWriteAfterRead
	}

	// Sticky: once a write has been refused, accepting a later one would leave
	// a hole in the middle of the body.
	if b.err != nil {
		return 0, b.err
	}

	length := int64(len(p))
	totalWritten := b.memBytesWritten + b.diskBytesWritten

	if b.maxBytes > 0 && totalWritten+length > b.maxBytes {
		b.err = ErrMaximumSizeExceeded
		return 0, b.err
	}

	if err := b.reserveDisk(length); err != nil {
		return 0, err
	}

	if b.diskBuffer != nil {
		return b.writeToDisk(p)
	}

	if b.memBytesWritten+length <= b.maxMemBytes {
		return b.writeToMemory(p)
	}

	// We're writing past the memory buffer, so we need to start the spill to disk
	err := b.createSpill()
	if err != nil {
		return 0, err
	}

	memWritten, err := b.writeToMemory(p[:b.maxMemBytes-b.memBytesWritten])
	if err != nil {
		return memWritten, err
	}

	diskWritten, err := b.writeToDisk(p[memWritten:])
	return memWritten + diskWritten, err
}

func (b *Buffer) Read(p []byte) (n int, err error) {
	b.setReader()
	return b.reader.Read(p)
}

// Err is why the buffer stopped accepting writes: ErrMaximumSizeExceeded,
// ErrBufferDiskLimitExceeded, or the error from creating a spill file. It is
// nil if the buffer has accepted every write.
func (b *Buffer) Err() error {
	return b.err
}

// Send copies the buffered body to w. A failure to read the body back is
// wrapped in ErrBufferSpillRead, so it can be told apart from w failing.
func (b *Buffer) Send(w io.Writer) error {
	b.setReader()
	_, err := io.Copy(w, b.reader)
	if err != nil && b.spillReader != nil && b.spillReader.err != nil {
		return fmt.Errorf("%w: %w", ErrBufferSpillRead, err)
	}
	return err
}

type readErrorRecorder struct {
	reader io.Reader
	err    error
}

func (r *readErrorRecorder) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

func (b *Buffer) Close() error {
	b.closeOnce.Do(func() {
		b.discardSpill()
		b.bufferSpool().release(b.diskReserved)
		b.diskReserved = 0
	})

	return nil
}

// reserveDisk claims room in the spool for the part of a write that will land
// on disk, before any of it is written, so a refused write leaves the buffer
// as it was.
func (b *Buffer) reserveDisk(length int64) error {
	toDisk := length
	if b.diskBuffer == nil {
		toDisk = max(0, b.memBytesWritten+length-b.maxMemBytes)
	}
	if toDisk == 0 {
		return nil
	}

	if !b.bufferSpool().reserve(toDisk) {
		b.err = ErrBufferDiskLimitExceeded
		return b.err
	}

	b.diskReserved += toDisk
	return nil
}

// bufferSpool keeps a zero Buffer usable, as it was before spools existed.
func (b *Buffer) bufferSpool() *BufferSpool {
	if b.spool == nil {
		b.spool = currentBufferSpool()
	}
	return b.spool
}

func (b *Buffer) writeToMemory(p []byte) (int, error) {
	n, err := b.memoryBuffer.Write(p)
	b.memBytesWritten += int64(n)
	return n, err
}

func (b *Buffer) writeToDisk(p []byte) (int, error) {
	n, err := b.diskBuffer.Write(p)
	b.diskBytesWritten += int64(n)
	return n, err
}

func (b *Buffer) setReader() {
	if b.reader == nil {
		if b.diskBuffer != nil {
			b.diskBuffer.Seek(0, 0)
			// Only the file can fail to read; the memory part, and a body that
			// never spilled, keep bytes.Buffer's WriteTo and its single write.
			b.spillReader = &readErrorRecorder{reader: b.diskBuffer}
			b.reader = io.MultiReader(&b.memoryBuffer, b.spillReader)
		} else {
			b.reader = &b.memoryBuffer
		}
	}
}

func (b *Buffer) createSpill() error {
	f, err := b.bufferSpool().createSpill()
	if err != nil {
		slog.Error("Buffer: failed to create spill file", "error", err)
		// Sticky, like a refused write: a retry would reserve its disk share
		// again and could land later bytes after a gap.
		b.err = err
		return err
	}

	b.diskBuffer = f
	slog.Debug("Buffer: spilling to disk", "file", b.diskBuffer.Name())

	return nil
}

func (b *Buffer) discardSpill() {
	if b.diskBuffer != nil {
		b.diskBuffer.Close()

		slog.Debug("Buffer: removing spill", "file", b.diskBuffer.Name())
		// Gone already means another proxy's startup cleanup got there first,
		// which it may: the open descriptor kept the body readable.
		err := os.Remove(b.diskBuffer.Name())
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Error("Buffer: failed to remove spill", "file", b.diskBuffer.Name(), "error", err)
		}
	}
}
