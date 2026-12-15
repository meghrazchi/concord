package billing_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/billing"
)

func TestVerifyHMAC(t *testing.T) {
	t.Parallel()
	secret := []byte("0123456789abcdef0123456789abcdef")
	body := []byte(`{"id":"evt_1"}`)
	good := billing.SignHMAC(secret, body)
	tests := []struct {
		name      string
		secret    []byte
		body      []byte
		signature string
		wantErr   bool
	}{
		{"valid", secret, body, good, false},
		{"tampered body", secret, []byte(`{"id":"evt_2"}`), good, true},
		{"wrong secret", []byte("another-secret-another-secret-xx"), body, good, true},
		{"not hex", secret, body, "zz", true},
		{"empty", secret, body, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := billing.VerifyHMAC(tt.secret, tt.body, tt.signature)
			if tt.wantErr {
				assert.ErrorIs(t, err, billing.ErrInvalidSignature)
				return
			}
			assert.NoError(t, err)
		})
	}
}
