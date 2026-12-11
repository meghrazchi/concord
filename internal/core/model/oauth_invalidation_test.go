package model_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestOAuthInvalidationValidate(t *testing.T) {
	t.Parallel()
	const (
		grant  = model.OAuthGrantID("ogr_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
		client = model.OAuthClientID("ocl_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
		org    = model.OrgID("org_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	)
	tests := map[string]struct {
		inv   model.OAuthInvalidation
		valid bool
	}{
		"grant":                    {model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant, GrantID: grant}, true},
		"client":                   {model.OAuthInvalidation{Scope: model.OAuthInvalidateClient, ClientID: client}, true},
		"organization":             {model.OAuthInvalidation{Scope: model.OAuthInvalidateOrg, OrgID: org}, true},
		"empty":                    {model.OAuthInvalidation{}, false},
		"unknown scope":            {model.OAuthInvalidation{Scope: "device", GrantID: grant}, false},
		"grant without ID":         {model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant}, false},
		"grant with a client ID":   {model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant, GrantID: model.OAuthGrantID(client)}, false},
		"client with malformed ID": {model.OAuthInvalidation{Scope: model.OAuthInvalidateClient, ClientID: "x"}, false},
		"org with a grant ID":      {model.OAuthInvalidation{Scope: model.OAuthInvalidateOrg, OrgID: model.OrgID(grant)}, false},
		"org naming only a grant":  {model.OAuthInvalidation{Scope: model.OAuthInvalidateOrg, GrantID: grant}, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if tc.valid {
				require.NoError(t, tc.inv.Validate())
			} else {
				require.ErrorIs(t, tc.inv.Validate(), model.ErrInvalid)
			}
		})
	}
}
