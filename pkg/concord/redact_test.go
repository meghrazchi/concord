package concord

import (
	"bytes"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCreatedCredentialRedaction(t *testing.T) {
	t.Parallel()
	c := CreatedCredential{Credential: Credential{ID: "cred_1"}, Secret: "concord_live_topsecret"}
	assert.NotContains(t, fmt.Sprintf("%v %s %#v", c, c, c), "topsecret")
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("created", "cred", c)
	assert.NotContains(t, buf.String(), "topsecret")
	assert.Contains(t, buf.String(), "cred_1")
}
