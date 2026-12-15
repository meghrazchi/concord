package docsite

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMainWritesTheSite(t *testing.T) {
	t.Parallel()
	outDir := filepath.Join(t.TempDir(), "site")
	var stderr bytes.Buffer
	code := Main([]string{"-root", repositoryRoot, "-proto-image", writeRegistryImage(t), "-out", outDir}, &stderr)
	require.Equal(t, 0, code, stderr.String())
	assert.Contains(t, stderr.String(), "wrote")
	for _, name := range []string{"index.html", "rest/index.html", "rpc/index.html", "tools/index.html", "errors.html", "guides/api.html", stylesheetPath} {
		assert.FileExists(t, filepath.Join(outDir, filepath.FromSlash(name)))
	}
}

func TestMainFailures(t *testing.T) {
	t.Parallel()
	image := writeRegistryImage(t)
	notAnImage := filepath.Join(t.TempDir(), "bad.binpb")
	require.NoError(t, os.WriteFile(notAnImage, []byte("not a descriptor set \xff\xff"), 0o600))
	emptyRoot := t.TempDir()
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))

	tests := map[string]struct {
		args []string
		code int
	}{
		"unknown flag":     {[]string{"-nope"}, 2},
		"no arguments":     {nil, 2},
		"no output":        {[]string{"-proto-image", image}, 2},
		"missing OpenAPI":  {[]string{"-root", emptyRoot, "-proto-image", image, "-out", t.TempDir()}, 1},
		"missing image":    {[]string{"-root", repositoryRoot, "-proto-image", filepath.Join(emptyRoot, "none"), "-out", t.TempDir()}, 1},
		"corrupt image":    {[]string{"-root", repositoryRoot, "-proto-image", notAnImage, "-out", t.TempDir()}, 1},
		"output is a file": {[]string{"-root", repositoryRoot, "-proto-image", image, "-out", filepath.Join(blocker, "site")}, 1},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var stderr bytes.Buffer
			assert.Equal(t, tc.code, Main(tc.args, &stderr), stderr.String())
			assert.NotEmpty(t, stderr.String())
		})
	}
}

func TestBuildFromRepositoryReportsMissingGuides(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "internal", "httpapi"), 0o750))
	openAPI, err := os.ReadFile("testdata/openapi.json")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, openAPIPath), openAPI, 0o600))
	_, err = buildFromRepository(root, writeRegistryImage(t))
	require.ErrorContains(t, err, "reading guide")
}
