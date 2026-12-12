package model_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestCredentialInvalidationValidate(t *testing.T) {
	t.Parallel()
	const (
		org  = model.OrgID("org_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
		cred = model.CredentialID("key_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	)
	tests := map[string]struct {
		inv      model.CredentialInvalidation
		wholeOrg bool
		valid    bool
	}{
		"one credential":       {model.CredentialInvalidation{OrgID: org, CredentialID: cred}, false, true},
		"whole organization":   {model.CredentialInvalidation{OrgID: org}, true, true},
		"empty":                {model.CredentialInvalidation{}, true, false},
		"malformed org":        {model.CredentialInvalidation{OrgID: "x"}, true, false},
		"malformed credential": {model.CredentialInvalidation{OrgID: org, CredentialID: "x"}, false, false},
		"credential as org":    {model.CredentialInvalidation{OrgID: model.OrgID(cred)}, true, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.wholeOrg, tc.inv.WholeOrg())
			if tc.valid {
				require.NoError(t, tc.inv.Validate())
			} else {
				require.ErrorIs(t, tc.inv.Validate(), model.ErrInvalid)
			}
		})
	}
}
