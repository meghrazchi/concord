package authn

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBearerToken(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		values  []string
		want    string
		wantErr error
	}{
		{name: "ok", values: []string{"Bearer abc"}, want: "abc"},
		{name: "lower scheme", values: []string{"bearer abc"}, want: "abc"},
		{name: "upper scheme", values: []string{"BEARER abc"}, want: "abc"},
		{name: "missing", wantErr: ErrNoCredentials},
		{name: "two headers", values: []string{"Bearer a", "Bearer b"}, wantErr: ErrMalformedAuthorization},
		{name: "basic", values: []string{"Basic abc"}, wantErr: ErrMalformedAuthorization},
		{name: "no token", values: []string{"Bearer "}, wantErr: ErrMalformedAuthorization},
		{name: "scheme only", values: []string{"Bearer"}, wantErr: ErrMalformedAuthorization},
		{name: "double space", values: []string{"Bearer  abc"}, wantErr: ErrMalformedAuthorization},
		{name: "inner space", values: []string{"Bearer a b"}, wantErr: ErrMalformedAuthorization},
		{name: "tab", values: []string{"Bearer\tabc"}, wantErr: ErrMalformedAuthorization},
		{name: "control char", values: []string{"Bearer ab\x7f"}, wantErr: ErrMalformedAuthorization},
		{name: "trailing newline", values: []string{"Bearer abc\n"}, wantErr: ErrMalformedAuthorization},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := http.Header{}
			for _, v := range tc.values {
				h.Add("Authorization", v)
			}
			got, err := BearerToken(h)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSetBearerToken(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	SetBearerToken(h, "concord_live_x")
	got, err := BearerToken(h)
	require.NoError(t, err)
	assert.Equal(t, "concord_live_x", got)
}
