package clamav_test

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/clamav"
	"github.com/meghrazchi/concord/internal/platform/clamav/clamavtest"
)

func TestScan(t *testing.T) {
	t.Parallel()
	srv := clamavtest.New(t)
	client := &clamav.Client{Addr: srv.Addr, ChunkSize: 7}

	verdict, err := client.Scan(t.Context(), strings.NewReader("hello world, a clean message"))
	require.NoError(t, err)
	assert.False(t, verdict.Infected)

	verdict, err = client.Scan(t.Context(), strings.NewReader("prefix "+clamavtest.EICAR+" suffix"))
	require.NoError(t, err)
	assert.True(t, verdict.Infected)
	assert.Equal(t, "Eicar-Test-Signature", verdict.Signature)

	verdict, err = client.Scan(t.Context(), strings.NewReader(""))
	require.NoError(t, err)
	assert.False(t, verdict.Infected)
	require.NoError(t, client.Ping(t.Context()))
	assert.Equal(t, 3, srv.Scans())
}

func TestScanFailsClosed(t *testing.T) {
	t.Parallel()
	t.Run("error reply", func(t *testing.T) {
		t.Parallel()
		srv := clamavtest.New(t)
		srv.SetMode(clamavtest.Error)
		_, err := (&clamav.Client{Addr: srv.Addr}).Scan(t.Context(), strings.NewReader("x"))
		require.ErrorIs(t, err, clamav.ErrUnavailable)
	})
	t.Run("hang", func(t *testing.T) {
		t.Parallel()
		srv := clamavtest.New(t)
		srv.SetMode(clamavtest.Hang)
		// timing: only waits for the client's own deadline to fire.
		_, err := (&clamav.Client{Addr: srv.Addr, Timeout: 200 * time.Millisecond}).Scan(t.Context(), strings.NewReader("x"))
		require.ErrorIs(t, err, clamav.ErrUnavailable)
	})
	t.Run("unreachable", func(t *testing.T) {
		t.Parallel()
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().String()
		require.NoError(t, ln.Close())
		c := &clamav.Client{Addr: addr}
		_, err = c.Scan(t.Context(), strings.NewReader("x"))
		require.ErrorIs(t, err, clamav.ErrUnavailable)
		require.ErrorIs(t, c.Ping(t.Context()), clamav.ErrUnavailable)
	})
	t.Run("too large", func(t *testing.T) {
		t.Parallel()
		srv := clamavtest.New(t)
		_, err := (&clamav.Client{Addr: srv.Addr, MaxBytes: 4}).Scan(t.Context(), strings.NewReader("12345"))
		require.ErrorIs(t, err, clamav.ErrTooLarge)
	})
	t.Run("reader error", func(t *testing.T) {
		t.Parallel()
		srv := clamavtest.New(t)
		_, err := (&clamav.Client{Addr: srv.Addr}).Scan(t.Context(), io.MultiReader(strings.NewReader("a"), errReader{}))
		require.Error(t, err)
		assert.NotErrorIs(t, err, clamav.ErrUnavailable)
	})
	t.Run("canceled", func(t *testing.T) {
		t.Parallel()
		srv := clamavtest.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := (&clamav.Client{Addr: srv.Addr}).Scan(ctx, strings.NewReader("x"))
		require.ErrorIs(t, err, clamav.ErrUnavailable)
	})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestParseReply(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		in       string
		infected bool
		sig      string
		err      bool
	}{
		"ok":            {in: "stream: OK"},
		"found":         {in: "stream: Win.Test.EICAR_HDB-1 FOUND", infected: true, sig: "Win.Test.EICAR_HDB-1"},
		"control chars": {in: "stream: a\x01b FOUND", infected: true, sig: "ab"},
		"only spaces":   {in: "stream: \x01 FOUND", infected: true, sig: "unknown"},
		"long":          {in: "stream: " + strings.Repeat("A", 500) + " FOUND", infected: true, sig: strings.Repeat("A", 128)},
		"error":         {in: "stream: size limit ERROR", err: true},
		"empty found":   {in: "stream:  FOUND", err: true},
		"garbage":       {in: "PONG", err: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v, err := clamav.ParseReply(tc.in)
			if tc.err {
				require.ErrorIs(t, err, clamav.ErrUnavailable)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.infected, v.Infected)
			assert.Equal(t, tc.sig, v.Signature)
		})
	}
}

func FuzzParseReply(f *testing.F) {
	for _, s := range []string{"stream: OK", "stream: X FOUND", "stream: ERROR", "", "stream: \x00 FOUND"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		v, err := clamav.ParseReply(input)
		if err != nil {
			if !errors.Is(err, clamav.ErrUnavailable) {
				t.Fatalf("error %v is not ErrUnavailable", err)
			}
			return
		}
		if v.Infected && (v.Signature == "" || len(v.Signature) > 128) {
			t.Fatalf("bad signature %q", v.Signature)
		}
		if !v.Infected && strings.TrimSpace(input) != "stream: OK" {
			t.Fatalf("clean verdict for %q", input)
		}
	})
}
