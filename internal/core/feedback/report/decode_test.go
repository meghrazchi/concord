package report_test

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/feedback/report"
	"github.com/meghrazchi/concord/internal/core/model"
)

func TestDecodeAccepts(t *testing.T) {
	t.Parallel()
	xml := fixture(t, "google-dmarc.xml")
	yahoo := fixture(t, "yahoo-dmarc.xml")
	tlsJSON := fixture(t, "google-tlsrpt.json")
	tests := []struct {
		name string
		in   []byte
		want []byte
	}{
		{"plain xml", xml, xml},
		{"plain json", tlsJSON, tlsJSON},
		{"bom and space", append([]byte("\xef\xbb\xbf \r\n"), xml...), append([]byte("\xef\xbb\xbf \r\n"), xml...)},
		{"gzip fixture", fixture(t, "google-dmarc.xml.gz"), xml},
		{"gzip json fixture", fixture(t, "google-tlsrpt.json.gz"), tlsJSON},
		{"zip fixture", fixture(t, "yahoo-dmarc.zip"), yahoo},
		{"zip stored", zipOf(t, zipEntry{name: "r.xml", body: xml, method: zip.Store}), xml},
		{"zip deflate", zipOf(t, zipEntry{name: "r.xml", body: xml, method: zip.Deflate}), xml},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := report.Decode(tt.in)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// encryptedZip flags the single entry of a stored archive as encrypted.
func encryptedZip(t *testing.T, body []byte) []byte {
	t.Helper()
	b := zipOf(t, zipEntry{name: "r.xml", body: body, method: zip.Store})
	// Local header flags at offset 6; central directory header flags at
	// offset 8 of the entry that starts with PK\x01\x02.
	binary.LittleEndian.PutUint16(b[6:], 1)
	cd := bytes.Index(b, []byte("PK\x01\x02"))
	require.Positive(t, cd)
	binary.LittleEndian.PutUint16(b[cd+8:], 1)
	return b
}

// methodZip sets an unsupported compression method on a stored archive.
func methodZip(t *testing.T, body []byte) []byte {
	t.Helper()
	b := zipOf(t, zipEntry{name: "r.xml", body: body, method: zip.Store})
	binary.LittleEndian.PutUint16(b[8:], 12) // bzip2
	cd := bytes.Index(b, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint16(b[cd+10:], 12)
	return b
}

// lyingZip declares a smaller uncompressed size than the deflated entry
// holds, so only the bounded read can stop it.
func lyingZip(t *testing.T, body []byte) []byte {
	t.Helper()
	b := zipOf(t, zipEntry{name: "r.xml", body: body, method: zip.Deflate})
	cd := bytes.Index(b, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint32(b[cd+24:], 10)
	return b
}

func TestDecodeRefuses(t *testing.T) {
	t.Parallel()
	xml := fixture(t, "google-dmarc.xml")
	zeros := make([]byte, report.MaxDecodedBytes+1024)
	bombBody := append([]byte("<feedback>"), zeros...)
	gzBomb := gz(t, bombBody)
	require.Less(t, len(gzBomb), report.MaxRawBytes, "the bomb must pass the raw size limit")
	zipBomb := zipOf(t, zipEntry{name: "r.xml", body: bombBody, method: zip.Deflate})
	require.Less(t, len(zipBomb), report.MaxRawBytes)
	tests := []struct {
		name string
		in   []byte
	}{
		{"empty", nil},
		{"oversize raw", append([]byte("<"), make([]byte, report.MaxRawBytes)...)},
		{"not a report", []byte("hello")},
		{"only space", []byte(" \n ")},
		{"gzip bomb", gzBomb},
		{"zip bomb", zipBomb},
		{"zip bomb with a lying size", lyingZip(t, bombBody)},
		{"zip lying size small", lyingZip(t, xml)},
		{"truncated gzip", gz(t, xml)[:40]},
		{"corrupt gzip checksum", func() []byte {
			b := gz(t, xml)
			b[len(b)-8] ^= 0xff
			return b
		}()},
		{"bad gzip header", []byte{0x1f, 0x8b, 0, 0}},
		{"two gzip members", append(gz(t, xml), gz(t, xml)...)},
		{"data after gzip", append(gz(t, xml), "junk"...)},
		{"gzip in gzip", gz(t, gz(t, xml))},
		{"zip in gzip", gz(t, zipOf(t, zipEntry{name: "r.xml", body: xml, method: zip.Deflate}))},
		{"gzip in zip", zipOf(t, zipEntry{name: "r.xml.gz", body: gz(t, xml), method: zip.Store})},
		{"gzip of text", gz(t, []byte("hello"))},
		{"zip two entries", zipOf(t, zipEntry{name: "a.xml", body: xml}, zipEntry{name: "b.xml", body: xml})},
		{"zip empty", zipOf(t)},
		{"zip directory", zipOf(t, zipEntry{name: "dir", dir: true})},
		{"zip encrypted", encryptedZip(t, xml)},
		{"zip unsupported method", methodZip(t, xml)},
		{"zip corrupt", []byte("PK\x03\x04garbage")},
		{"zip entry header missing", badHeaderOffsetZip(t, xml)},
		{"zip entry crc mismatch", badCRCZip(t, xml)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := report.Decode(tt.in)
			require.ErrorIs(t, err, model.ErrInvalid)
			assert.Nil(t, got)
		})
	}
}

// centralEntry returns the offset of the first central directory entry.
func centralEntry(t *testing.T, b []byte) int {
	t.Helper()
	i := bytes.Index(b, []byte("PK\x01\x02"))
	require.Positive(t, i)
	return i
}

// badHeaderOffsetZip is a valid archive whose central directory points
// its one entry at a local header that is not there, so opening the entry
// fails although the directory reads.
func badHeaderOffsetZip(t *testing.T, body []byte) []byte {
	t.Helper()
	b := zipOf(t, zipEntry{name: "r.xml", body: body, method: zip.Store})
	i := centralEntry(t, b)
	binary.LittleEndian.PutUint32(b[i+42:], 1) // local header offset
	return b
}

// badCRCZip is a stored archive whose recorded CRC-32 (central directory
// and local header) does not match its content.
func badCRCZip(t *testing.T, body []byte) []byte {
	t.Helper()
	b := zipOf(t, zipEntry{name: "r.xml", body: body, method: zip.Store})
	binary.LittleEndian.PutUint32(b[14:], 0xdeadbeef)
	binary.LittleEndian.PutUint32(b[centralEntry(t, b)+16:], 0xdeadbeef)
	return b
}
