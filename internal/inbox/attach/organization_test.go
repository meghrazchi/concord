package attach_test

import (
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/attach"
	"github.com/meghrazchi/concord/internal/inbox/attach/s3test"
)

const otherOrg = "org_01JE5Z3W3Q8V7K2N4M6P8R0T9Z"

func TestOrganizationPrefix(t *testing.T) {
	t.Parallel()
	prefix, err := attach.OrganizationPrefix(org)
	require.NoError(t, err)
	assert.Equal(t, "inbound/"+org+"/", prefix)
	for _, bad := range []string{"", "org_x", "../" + org, org + "/x"} {
		_, err := attach.OrganizationPrefix(bad)
		require.ErrorIs(t, err, attach.ErrInvalid, bad)
	}
}

func TestMemoryDeleteOrganizationKeepsOtherOrganizations(t *testing.T) {
	t.Parallel()
	store := &attach.Memory{}
	mine, theirs := obj("mine"), obj("theirs")
	theirs.OrgID = otherOrg
	for _, object := range []attach.Object{mine, theirs} {
		_, err := store.Put(t.Context(), object)
		require.NoError(t, err)
	}

	require.NoError(t, store.DeleteOrganization(t.Context(), org))
	assert.Equal(t, 1, store.Count())
	require.NoError(t, store.DeleteOrganization(t.Context(), org), "a repeat succeeds")
	require.ErrorIs(t, store.DeleteOrganization(t.Context(), "bad"), attach.ErrInvalid)
	store.DeleteErr = assert.AnError
	require.ErrorIs(t, store.DeleteOrganization(t.Context(), org), assert.AnError)
}

func TestNoneDeletesNothing(t *testing.T) {
	t.Parallel()
	require.NoError(t, attach.None{}.DeleteOrganization(t.Context(), org))
}

func TestS3DeleteOrganizationRemovesEveryPageAndNothingElse(t *testing.T) {
	t.Parallel()
	server := s3test.New(t, "inbound", "inbound/"+org+"/a", "inbound/"+org+"/b", "inbound/"+org+"/c", "inbound/"+otherOrg+"/a")
	store, err := attach.NewS3(t.Context(), attach.S3Config{
		Endpoint: server.URL, Bucket: "inbound", PathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("AK", "SK", ""),
	})
	require.NoError(t, err)

	require.NoError(t, store.DeleteOrganization(t.Context(), org))
	assert.Equal(t, []string{"inbound/" + otherOrg + "/a"}, server.Keys(), "three objects over two pages are gone, the other organization's stays")
	require.NoError(t, store.DeleteOrganization(t.Context(), org), "a rerun finds nothing")
	require.ErrorIs(t, store.DeleteOrganization(t.Context(), "bad"), attach.ErrInvalid)
}

func TestS3DeleteOrganizationFailuresKeepTheObjects(t *testing.T) {
	t.Parallel()
	for name, method := range map[string]string{"list": http.MethodGet, "delete": http.MethodDelete} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := s3test.New(t, "inbound", "inbound/"+org+"/a")
			server.FailMethod(method)
			store, err := attach.NewS3(t.Context(), attach.S3Config{
				Endpoint: server.URL, Bucket: "inbound", PathStyle: true,
				Credentials: credentials.NewStaticCredentialsProvider("AK", "SK", ""),
			})
			require.NoError(t, err)

			err = store.DeleteOrganization(t.Context(), org)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), server.URL, "errors never name the endpoint")
			assert.NotContains(t, err.Error(), org, "errors never name the organization")
			assert.Len(t, server.Keys(), 1)
		})
	}
}
