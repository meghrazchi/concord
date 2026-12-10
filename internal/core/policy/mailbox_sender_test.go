package policy_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// fakeAliases serves the aliases of acme.com by local part.
type fakeAliases struct {
	byLocal map[string]model.Alias
	err     error
}

func (f fakeAliases) GetAliasByLocalPart(_ context.Context, org model.OrgID, _ model.DomainID, local string) (model.Alias, error) {
	if f.err != nil {
		return model.Alias{}, f.err
	}
	a, ok := f.byLocal[local]
	if !ok || org != orgID {
		return model.Alias{}, model.ErrNotFound
	}
	return a, nil
}

func TestMailboxPrincipalMaySendAsItsAddressesOnly(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	aliases := fakeAliases{byLocal: map[string]model.Alias{
		"sales":   {LocalPart: "sales", Targets: []string{"ana@acme.com", "bo@acme.com"}},
		"billing": {LocalPart: "billing", Targets: []string{"bo@acme.com"}},
	}}
	cases := []struct {
		name    string
		from    string
		envFrom string
		reader  policy.AliasReader // nil: the default aliases
		noAlias bool
		want    reason.Reason // empty: accepted
	}{
		{name: "own address", from: "ana@acme.com"},
		{name: "alias that targets the mailbox", from: "sales@acme.com"},
		{name: "alias with the envelope too", from: "sales@acme.com", envFrom: "sales@acme.com"},
		{name: "alias of another mailbox", from: "billing@acme.com", want: reason.UnauthorizedScope},
		{name: "unknown address", from: "ceo@acme.com", want: reason.UnauthorizedScope},
		{name: "literal catch-all local part", from: "*@acme.com", want: reason.UnauthorizedScope},
		{name: "unknown domain", from: "ana@other.org", want: reason.UnauthorizedScope},
		{name: "envelope sender not allowed", from: "ana@acme.com", envFrom: "billing@acme.com", want: reason.UnauthorizedScope},
		{name: "no alias reader allows only the mailbox", from: "sales@acme.com", noAlias: true, want: reason.UnauthorizedScope},
		{name: "alias lookup fails", from: "sales@acme.com", reader: fakeAliases{err: boom}, want: reason.Unavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := newEnv()
			deps := fixture.deps()
			deps.Aliases = aliases
			if tc.reader != nil {
				deps.Aliases = tc.reader
			}
			if tc.noAlias {
				deps.Aliases = nil
			}
			engine, err := policy.New(deps, fixture.cfg, fixture.clock)
			require.NoError(t, err)
			in := input()
			in.Principal = model.Principal{
				OrgID: orgID, Kind: model.CredentialMailbox, Scopes: []model.Scope{model.ScopeSendTx},
				DeviceCredentialID: "apw_test", MailboxID: "mbx_test", MailboxAddress: "ana@acme.com",
			}
			in.From, in.EnvelopeFrom = tc.from, tc.envFrom
			_, err = engine.Evaluate(t.Context(), in)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			requireReason(t, err, tc.want)
		})
	}
}
