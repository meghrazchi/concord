package report

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Size limits of a report.
const (
	// MaxRawBytes bounds a report as received (compressed or not).
	MaxRawBytes = 10 << 20
	// MaxDecodedBytes bounds a report after decompression.
	MaxDecodedBytes = 32 << 20
	// MaxRecords bounds the records of a DMARC report.
	MaxRecords = 50000
)

var (
	gzipMagic = []byte{0x1f, 0x8b}
	zipMagic  = []byte("PK\x03\x04")
	utf8BOM   = []byte("\xef\xbb\xbf")
)

// Decode returns the document inside a report attachment: the content of
// a single-member gzip stream, of a zip archive holding exactly one
// regular file (stored or deflated, not encrypted), or the input itself
// when it is plain XML or JSON. The input is at most MaxRawBytes and the
// result at most MaxDecodedBytes; a result that is itself compressed is
// refused (no nesting). Errors match model.ErrInvalid.
func Decode(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, model.Invalid("data", "is empty")
	}
	if len(raw) > MaxRawBytes {
		return nil, model.Invalid("data", "is larger than 10 MiB")
	}
	var (
		out []byte
		err error
	)
	switch {
	case bytes.HasPrefix(raw, gzipMagic):
		out, err = gunzip(raw)
	case bytes.HasPrefix(raw, zipMagic):
		out, err = unzip(raw)
	default:
		if err := checkPlain(raw); err != nil {
			return nil, err
		}
		return raw, nil
	}
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(out, gzipMagic) || bytes.HasPrefix(out, zipMagic) {
		return nil, model.Invalid("data", "is compressed more than once")
	}
	if err := checkPlain(out); err != nil {
		return nil, err
	}
	return out, nil
}

// checkPlain accepts a document that starts (after an optional UTF-8 byte
// order mark and white space) with '<' or '{'.
func checkPlain(b []byte) error {
	b = bytes.TrimLeft(bytes.TrimPrefix(b, utf8BOM), " \t\r\n")
	if len(b) == 0 || (b[0] != '<' && b[0] != '{') {
		return model.Invalid("data", "is not an XML or JSON report, nor gzip or zip")
	}
	return nil
}

// readBounded reads r to the end, failing past MaxDecodedBytes.
func readBounded(r io.Reader) ([]byte, error) {
	out, err := io.ReadAll(io.LimitReader(r, MaxDecodedBytes+1))
	if err != nil {
		return nil, model.Invalid("data", "is not a valid compressed report")
	}
	if len(out) > MaxDecodedBytes {
		return nil, model.Invalid("data", "decompresses to more than 32 MiB")
	}
	return out, nil
}

// gunzip decodes exactly one gzip member with nothing after it.
func gunzip(raw []byte) ([]byte, error) {
	compressed := bytes.NewReader(raw)
	gzipReader, err := gzip.NewReader(compressed)
	if err != nil {
		return nil, model.Invalid("data", "is not a valid gzip stream")
	}
	gzipReader.Multistream(false)
	// readBounded read the member to io.EOF, which verifies its CRC-32
	// and size; Close then only reports that same, nil, state.
	out, err := readBounded(gzipReader)
	if err != nil {
		return nil, err
	}
	// bytes.Reader is an io.ByteReader, so gzip read from it directly:
	// what is left is what followed the member.
	if compressed.Len() > 0 {
		return nil, model.Invalid("data", "has data after the gzip stream")
	}
	return out, nil
}

// unzip decodes a zip archive of exactly one regular file.
func unzip(raw []byte) ([]byte, error) {
	archive, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, model.Invalid("data", "is not a valid zip archive")
	}
	if len(archive.File) != 1 {
		return nil, model.Invalid("data", "must be a zip archive of exactly one file")
	}
	file := archive.File[0]
	switch {
	case !file.Mode().IsRegular():
		return nil, model.Invalid("data", "must be a zip archive of one regular file")
	case file.Flags&0x1 != 0:
		return nil, model.Invalid("data", "is an encrypted zip archive")
	case file.Method != zip.Store && file.Method != zip.Deflate:
		return nil, model.Invalid("data", "uses an unsupported zip compression method")
	case file.UncompressedSize64 > MaxDecodedBytes:
		return nil, model.Invalid("data", "decompresses to more than 32 MiB")
	}
	rc, err := file.Open()
	if err != nil {
		return nil, model.Invalid("data", "is not a valid zip archive")
	}
	// A file read to io.EOF has had its CRC-32 and size checked, and
	// closing an archive entry read from memory releases nothing, so a
	// Close error cannot follow a successful read.
	out, err := readBounded(rc)
	_ = rc.Close() //nolint:gosec // G104: see above, no error can follow a full read
	return out, err
}
