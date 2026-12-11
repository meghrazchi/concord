package export_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/attach"
	"github.com/meghrazchi/concord/internal/inbox/attach/s3test"
	"github.com/meghrazchi/concord/internal/inbox/export"
)

const (
	otherOrg     = "org_01JE5Z3W3Q8V7K2N4M6P8R0T9Z"
	otherRequest = "mdr_01JE5Z3W3Q8V7K2N4M6P8R0T9Z"
)

func TestOrganizationPrefix(t *testing.T) {
	t.Parallel()
	prefix, err := export.OrganizationPrefix(org)
	require.NoError(t, err)
	assert.Equal(t, "exports/"+org+"/", prefix)
	_, err = export.OrganizationPrefix("../" + org)
	require.ErrorIs(t, err, export.ErrInvalid)
}

func TestMemoryDeleteOrganizationKeepsOtherOrganizations(t *testing.T) {
	t.Parallel()
	store := &export.Memory{}
	for _, owner := range []string{org, otherOrg} {
		_, err := store.Put(t.Context(), owner, request, strings.NewReader("x"), 1)
		require.NoError(t, err)
	}

	require.NoError(t, store.DeleteOrganization(t.Context(), org))
	assert.Equal(t, 1, store.Count())
	require.NoError(t, store.DeleteOrganization(t.Context(), org), "a repeat succeeds")
	require.ErrorIs(t, store.DeleteOrganization(t.Context(), "bad"), export.ErrInvalid)
	store.DeleteErr = assert.AnError
	require.ErrorIs(t, store.DeleteOrganization(t.Context(), org), assert.AnError)
	require.NoError(t, export.None{}.DeleteOrganization(t.Context(), org))
}

func TestS3DeleteOrganizationRemovesEveryExportOfThatOrganization(t *testing.T) {
	t.Parallel()
	server := s3test.New(t, "exports-bucket",
		"exports/"+org+"/"+request+".mbox", "exports/"+org+"/"+otherRequest+".mbox", "exports/"+org+"/mdr_01JE5Z3W3Q8V7K2N4M6P8R0T0A.mbox",
		"exports/"+otherOrg+"/"+request+".mbox")
	store, err := export.NewS3(t.Context(), attach.S3Config{
		Endpoint: server.URL, Bucket: "exports-bucket", PathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("AK", "SK", ""),
	})
	require.NoError(t, err)

	require.NoError(t, store.DeleteOrganization(t.Context(), org))
	assert.Equal(t, []string{"exports/" + otherOrg + "/" + request + ".mbox"}, server.Keys())
	require.ErrorIs(t, store.DeleteOrganization(t.Context(), "bad"), export.ErrInvalid)

	server.FailMethod("GET")
	require.Error(t, store.DeleteOrganization(t.Context(), org))
}
