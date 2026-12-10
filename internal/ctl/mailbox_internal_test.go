package ctl

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportStatePath(t *testing.T) {
	t.Parallel()
	got, err := importStatePath("/tmp/my-state.json")
	require.NoError(t, err)
	assert.Equal(t, "/tmp/my-state.json", got)

	got, err = importStatePath("")
	if err != nil {
		return // no user config directory on this machine
	}
	assert.Equal(t, stateFileName, filepath.Base(got))
	assert.Equal(t, "concord", filepath.Base(filepath.Dir(got)))
}

func TestIMAPAddress(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, address, host string
		wantErr           bool
	}{
		{in: "imap.gmail.com", address: "imap.gmail.com:993", host: "imap.gmail.com"},
		{in: "outlook.office365.com:993", address: "outlook.office365.com:993", host: "outlook.office365.com"},
		{in: " mail.example.org ", address: "mail.example.org:993", host: "mail.example.org"},
		{in: "mail.example.org:1993", address: "mail.example.org:1993", host: "mail.example.org"},
		{in: "[::1]:993", address: "[::1]:993", host: "::1"},
		{in: "[::1]", address: "[::1]:993", host: "::1"},
		{in: "", wantErr: true},
		{in: "host:", wantErr: true},
		{in: ":993", wantErr: true},
		{in: "a b", wantErr: true},
		{in: "a/b", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.in, func(t *testing.T) {
			t.Parallel()
			address, host, err := imapAddress(test.in)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.address, address)
			assert.Equal(t, test.host, host)
		})
	}
}

func TestIsLoopbackHost(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"localhost", "LOCALHOST", "127.0.0.1", "127.9.9.9", "::1"} {
		assert.True(t, isLoopbackHost(host), host)
	}
	for _, host := range []string{"imap.gmail.com", "192.0.2.1", "localhost.example.org", "", "0.0.0.0"} {
		assert.False(t, isLoopbackHost(host), host)
	}
}
