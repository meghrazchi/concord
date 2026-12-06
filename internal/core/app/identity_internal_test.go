package app

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
)

type fakeSender struct {
	got *message.SendRequest
	p   model.Principal
	err error
}

func (f *fakeSender) SendMessage(ctx context.Context, req *message.SendRequest) (message.Result, error) {
	f.got = req
	f.p, _ = rpc.RequirePrincipal(ctx)
	return message.Result{}, f.err
}

// TestPlatformMailerUsesTheMessagePath checks identity mail is a normal
// transactional send of the platform organization, so the policy runs.
func TestPlatformMailerUsesTheMessagePath(t *testing.T) {
	t.Parallel()
	s := &fakeSender{}
	m := platformMailer{send: s, org: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V", from: "no-reply@concord.test"}
	require.NoError(t, m.Send(t.Context(), identity.Mail{To: "a@example.com", Subject: "S", Text: "T", IdempotencyKey: "k"}))
	assert.Equal(t, model.OrgID("org_01JE5Z3W3Q8V7K2N4M6P8R0T2V"), s.p.OrgID)
	assert.Equal(t, []model.Scope{model.ScopeSendTx}, s.p.Scopes, "only the transactional send scope")
	assert.Equal(t, model.StreamTransactional, s.got.Stream)
	assert.Equal(t, "no-reply@concord.test", s.got.From)
	assert.Equal(t, []string{"a@example.com"}, s.got.To)
	assert.Equal(t, "k", s.got.IdempotencyKey)

	s.err = model.ErrUnavailable
	require.ErrorIs(t, m.Send(t.Context(), identity.Mail{To: "a@example.com"}), model.ErrUnavailable)
}
