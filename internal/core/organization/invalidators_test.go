package organization_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/organization"
)

func TestInvalidatorsDropEveryCache(t *testing.T) {
	t.Parallel()
	const org = model.OrgID("org_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	first, second := &invalidations{}, &invalidations{}

	organization.Invalidators{first, second}.InvalidateOrg(t.Context(), org)
	organization.Invalidators{}.InvalidateOrg(t.Context(), org)

	assert.Equal(t, []model.OrgID{org}, first.seen())
	assert.Equal(t, []model.OrgID{org}, second.seen())
}
