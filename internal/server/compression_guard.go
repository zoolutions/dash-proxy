package server

import (
	"bytes"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"

	"github.com/klauspost/compress/gzip"
)

// BREACH recovers a secret from a compressed response by watching its length
// shrink as a reflected guess starts to match it. Two guards make that harder:
// random padding, so the length no longer tracks the content alone, and
// skipping compression outright for the responses most likely to hold a secret
// next to reflected input.

const (
	// DefaultCompressionJitter is the padding Thruster applies by default, which
	// is what the apps moving onto the proxy have today.
	DefaultCompressionJitter = 32

	// MaxCompressionJitter bounds the padding. Past a few hundred bytes it buys
	// no noise worth the bandwidth, and a gzip comment much longer stops
	// decoding in some clients: Go's own gzip reader refuses a header string
	// over 511 bytes.
	MaxCompressionJitter = 256

	// CompressionJitterDisabled is the stored form of --compress-jitter 0. Zero
	// itself means "the default", both because it is what a state file written
	// before padding existed restores and because gob drops zero values on the
	// RPC socket.
	CompressionJitterDisabled = -1

	// zstdSkippableFrameMagic is the first of the sixteen magic numbers RFC 8878
	// reserves for skippable frames, which every decoder must step over.
	zstdSkippableFrameMagic = 0x184D2A50
)

// credentialRequestHeaders are the request headers that mark a response as
// user-specific, the same set Thruster's guard looks at.
var credentialRequestHeaders = []string{"Cookie", "Authorization", "X-Csrf-Token"}

func requestCarriesCredentials(r *http.Request) bool {
	for _, name := range credentialRequestHeaders {
		if r.Header.Get(name) != "" {
			return true
		}
	}
	return false
}

// jitterLength draws this response's padding. math/rand/v2's global source is
// ChaCha8 seeded from the OS, so the draw is not predictable from outside.
func jitterLength(maximum int) int {
	if maximum <= 0 {
		return 0
	}
	return rand.IntN(maximum + 1)
}

// startPadding puts padding that belongs at the head of the stream in place. It
// must run after the encoder is reset and before its first write.
//
// gzip carries it in the header's comment field (FCOMMENT), where klauspost's
// gzhttp puts its jitter too. The comment is not compressed, so its content
// does not matter, only its length; it must just be Latin-1 without a NUL.
func startPadding(encoding string, encoder responseEncoder, padding int) {
	if gzipWriter, ok := encoder.(*gzip.Writer); ok && encoding == EncodingGzip {
		gzipWriter.Comment = strings.Repeat(" ", padding)
	}
}

// closePadded finishes the stream with any padding that belongs at its tail.
//
// zstd gets a skippable frame after the compressed one. brotli gets a metadata
// meta-block (RFC 7932 section 9.2) before the final one: the writer has no API
// for one, but Flush leaves the stream on a byte boundary with no bits pending,
// which is exactly where a meta-block may start, so it is written straight to
// the underlying writer in between.
func closePadded(encoding string, encoder responseEncoder, w io.Writer, padding int) error {
	switch {
	case padding > 0 && encoding == EncodingBrotli:
		if err := encoder.Flush(); err != nil {
			return err
		}
		if _, err := w.Write(brotliMetadataBlock(padding)); err != nil {
			return err
		}
		return encoder.Close()

	case padding > 0 && encoding == EncodingZstd:
		if err := encoder.Close(); err != nil {
			return err
		}
		_, err := w.Write(zstdSkippableFrame(padding))
		return err

	default:
		return encoder.Close()
	}
}

// zstdSkippableFrame is a frame of padding bytes: the magic number, the length
// of what follows, then that many bytes, all little-endian.
func zstdSkippableFrame(padding int) []byte {
	frame := make([]byte, 8+padding)
	binary.LittleEndian.PutUint32(frame[0:4], zstdSkippableFrameMagic)
	binary.LittleEndian.PutUint32(frame[4:8], uint32(padding))
	return frame
}

// brotliMetadataBlock is a meta-block a decoder skips over, holding padding
// bytes. Its header, least significant bit first:
//
//	ISLAST       1 bit   0, more meta-blocks follow
//	MNIBBLES     2 bits  3, which means "zero nibbles": a metadata block
//	reserved     1 bit   0
//	MSKIPBYTES   2 bits  how many bytes MSKIPLEN-1 takes
//	MSKIPLEN-1   8 bits per MSKIPBYTES
//
// then zero bits up to the byte boundary, then MSKIPLEN bytes of metadata.
// MSKIPLEN-1 is written in as few bytes as it fits, which keeps its top byte
// non-zero whenever there is more than one, as the format requires.
func brotliMetadataBlock(padding int) []byte {
	skipLength := uint32(padding - 1)

	skipBytes := uint32(1)
	for skipLength>>(8*skipBytes) != 0 {
		skipBytes++
	}

	header := uint32(0b110) | skipBytes<<4 | skipLength<<6
	headerBits := 6 + 8*skipBytes
	headerBytes := (headerBits + 7) / 8

	block := bytes.NewBuffer(make([]byte, 0, int(headerBytes)+padding))
	for i := range headerBytes {
		block.WriteByte(byte(header >> (8 * i)))
	}
	block.Write(make([]byte, padding))

	return block.Bytes()
}
