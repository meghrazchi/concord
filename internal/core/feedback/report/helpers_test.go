package report_test

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// now is the receive time of every test report (the fixtures cover
// 2026-12-06).
var now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func fixture(tb testing.TB, name string) []byte {
	tb.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(tb, err)
	return b
}

func gz(tb testing.TB, b []byte) []byte {
	tb.Helper()
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	require.NoError(tb, err)
	_, err = w.Write(b)
	require.NoError(tb, err)
	require.NoError(tb, w.Close())
	return buf.Bytes()
}

type zipEntry struct {
	name   string
	body   []byte
	method uint16
	dir    bool
}

func zipOf(tb testing.TB, entries ...zipEntry) []byte {
	tb.Helper()
	var buf bytes.Buffer
	zipWriter := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: e.method}
		if e.dir {
			h.Name += "/"
		}
		f, err := zipWriter.CreateHeader(h)
		require.NoError(tb, err)
		if !e.dir {
			_, err = f.Write(e.body)
			require.NoError(tb, err)
		}
	}
	require.NoError(tb, zipWriter.Close())
	return buf.Bytes()
}
