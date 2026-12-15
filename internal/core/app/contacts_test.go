package app

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// recordingSender is a sender that records the request and the principal on
// its context and answers with result.
type recordingSender struct {
	request   *message.SendRequest
	principal model.Principal
	result    message.Result
	err       error
}

func (s *recordingSender) SendMessage(ctx context.Context, req *message.SendRequest) (message.Result, error) {
	s.request = req
	s.principal, _ = rpc.PrincipalFrom(ctx)
	return s.result, s.err
}

func TestConfirmationMailerSendsTransactionally(t *testing.T) {
	t.Parallel()
	sender := &recordingSender{result: message.Result{
		MessageID: "msg_1", Recipients: []message.RecipientResult{{Email: "ada@example.com", Status: model.RecipientQueued}},
	}}
	principal := model.Principal{OrgID: "org_1", Kind: model.CredentialLive, Scopes: []model.Scope{model.ScopeSendTx}}

	id, err := confirmationMailer{send: sender}.SendConfirmation(t.Context(), principal, contact.ConfirmationMail{
		From: "news@acme.example", To: "ada@example.com", Subject: "Confirm", Text: "link", IdempotencyKey: "confirm-1",
	})

	require.NoError(t, err)
	assert.Equal(t, model.MessageID("msg_1"), id)
	assert.Equal(t, model.StreamTransactional, sender.request.Stream)
	assert.Equal(t, []string{"ada@example.com"}, sender.request.To)
	assert.Equal(t, "org_1", string(sender.principal.OrgID), "the message is sent as the caller's organization")
}

func TestConfirmationMailerReportsRefusals(t *testing.T) {
	t.Parallel()
	principal := model.Principal{OrgID: "org_1", Scopes: []model.Scope{model.ScopeSendTx}}
	mail := contact.ConfirmationMail{From: "news@acme.example", To: "ada@example.com", Text: "link", IdempotencyKey: "confirm-1"}

	suppressed := &recordingSender{result: message.Result{
		MessageID: "msg_1", Recipients: []message.RecipientResult{{Status: model.RecipientSuppressed, Reason: reason.Suppressed}},
	}}
	_, err := confirmationMailer{send: suppressed}.SendConfirmation(t.Context(), principal, mail)
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, reason.Suppressed, rejection.Reason)

	failing := &recordingSender{err: errors.New("policy refused")}
	_, err = confirmationMailer{send: failing}.SendConfirmation(t.Context(), principal, mail)
	require.ErrorIs(t, err, failing.err)
}
