package ctl_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/platform/version"
)

func run(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = ctl.Run(t.Context(), args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestVersion(t *testing.T) {
	t.Parallel()
	code, out, _ := run(t, "version")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Equal(t, "concordctl "+version.String()+"\n", out)

	code, out, _ = run(t, "version", "-json")
	assert.Equal(t, ctl.ExitOK, code)
	var info version.Info
	require.NoError(t, json.Unmarshal([]byte(out), &info))
	assert.Equal(t, version.Get(), info)
}

func TestUsageAndErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args     []string
		code     int
		inStdout string
		inStderr string
	}{
		{nil, ctl.ExitUsage, "", "Usage: concordctl"},
		{[]string{"help"}, ctl.ExitOK, "Usage: concordctl", ""},
		{[]string{"--help"}, ctl.ExitOK, "Usage: concordctl", ""},
		{[]string{"frobnicate"}, ctl.ExitUsage, "", `unknown command "frobnicate"`},
		{[]string{"version", "-nope"}, ctl.ExitUsage, "", "flag provided but not defined"},
		{[]string{"version", "extra"}, ctl.ExitUsage, "", `unexpected argument "extra"`},
		{[]string{"version", "-h"}, ctl.ExitOK, "", "-json"},
	}
	for _, tc := range cases {
		code, out, errOut := run(t, tc.args...)
		assert.Equal(t, tc.code, code, tc.args)
		assert.Contains(t, out, tc.inStdout, tc.args)
		assert.Contains(t, errOut, tc.inStderr, tc.args)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestWriteFailures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	assert.Equal(t, ctl.ExitError, ctl.Run(ctx, []string{"version"}, failWriter{}, failWriter{}))
	assert.Equal(t, ctl.ExitError, ctl.Run(ctx, []string{"version", "-json"}, failWriter{}, failWriter{}))
	assert.Equal(t, ctl.ExitError, ctl.Run(ctx, []string{"help"}, failWriter{}, failWriter{}))
	assert.Equal(t, ctl.ExitError, ctl.Run(ctx, []string{"nope"}, failWriter{}, failWriter{}))
	assert.Equal(t, ctl.ExitError, ctl.Run(ctx, []string{"version", "x"}, failWriter{}, failWriter{}))
}
