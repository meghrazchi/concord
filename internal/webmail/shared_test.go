package webmail_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/webmail"
)

// sharedAccess is ana's own account and two shared ones: acc-team may be
// written, acc-news is read only.
var sharedAccess = webmail.Access{AccountID: accountID, Shared: map[string]bool{"acc-team": true, "acc-news": false}}

func TestValidateRequestOnSharedAccounts(t *testing.T) {
	t.Parallel()
	const sieveCapability = `"urn:ietf:params:jmap:sieve"`
	tests := map[string]struct {
		body string
		kind webmail.RejectionKind // empty: accepted
	}{
		"read a read-only account":   {request(mailCapability, call("Email/query", `{"accountId":"acc-news"}`)), ""},
		"read a writable account":    {request(mailCapability, call("Email/get", `{"accountId":"acc-team"}`)), ""},
		"mark mail on a writable":    {request(mailCapability, call("Email/set", `{"accountId":"acc-team","update":{"e":{"keywords/$seen":true}}}`)), ""},
		"mark mail on a read-only":   {request(mailCapability, call("Email/set", `{"accountId":"acc-news"}`)), webmail.RejectReadOnlyAccount},
		"import into a read-only":    {request(mailCapability, call("Email/import", `{"accountId":"acc-news"}`)), webmail.RejectReadOnlyAccount},
		"copy out of a read-only":    {request(mailCapability, call("Email/copy", `{"accountId":"acc-ana","fromAccountId":"acc-news"}`)), ""},
		"copy into a read-only":      {request(mailCapability, call("Email/copy", `{"accountId":"acc-news","fromAccountId":"acc-ana"}`)), webmail.RejectReadOnlyAccount},
		"copy into a writable":       {request(mailCapability, call("Email/copy", `{"accountId":"acc-team","fromAccountId":"acc-ana"}`)), ""},
		"copy from an ungranted one": {request(mailCapability, call("Email/copy", `{"accountId":"acc-ana","fromAccountId":"acc-other"}`)), webmail.RejectWrongAccount},
		"an ungranted account":       {request(mailCapability, call("Email/get", `{"accountId":"acc-other"}`)), webmail.RejectWrongAccount},
		"folders of a shared one":    {request(mailCapability, call("Mailbox/set", `{"accountId":"acc-team"}`)), webmail.RejectOwnAccountOnly},
		"read folders of a shared":   {request(mailCapability, call("Mailbox/get", `{"accountId":"acc-team"}`)), ""},
		"sending as a shared one": {request(`"urn:ietf:params:jmap:submission"`,
			call("EmailSubmission/set", `{"accountId":"acc-team","create":{"s":{"envelope":{"mailFrom":{"email":"ana@acme.test"}}}}}`)), webmail.RejectOwnAccountOnly},
		"identities of a shared": {request(mailCapability, call("Identity/get", `{"accountId":"acc-team"}`)), webmail.RejectOwnAccountOnly},
		"sieve of a shared one":  {request(sieveCapability, call("SieveScript/get", `{"accountId":"acc-team"}`)), webmail.RejectOwnAccountOnly},
		"sieve of the mailbox":   {request(sieveCapability, call("SieveScript/get", `{"accountId":"acc-ana"}`)), ""},
		"a shared account by reference": {request(mailCapability,
			call("Email/get", `{"#accountId":{"resultOf":"c0","name":"x","path":"/p"}}`)), webmail.RejectWrongAccount},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checked, err := webmail.ValidateRequest([]byte(tc.body), sharedAccess, address, webmail.Limits{})
			if tc.kind == "" {
				require.NoError(t, err)
				assert.NotEmpty(t, checked.Body)
				return
			}
			rejection, ok := webmail.AsRejection(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.kind, rejection.Kind)
			assert.Empty(t, checked.Body)
		})
	}
}

func TestValidateRequestRefusesSharedAccountsTheCoreDidNotGrant(t *testing.T) {
	t.Parallel()
	// Without grants the same request names a stranger's account.
	_, err := webmail.ValidateRequest([]byte(request(mailCapability, call("Email/get", `{"accountId":"acc-team"}`))),
		webmail.Access{AccountID: accountID}, address, webmail.Limits{})
	rejection, ok := webmail.AsRejection(err)
	require.True(t, ok)
	assert.Equal(t, webmail.RejectWrongAccount, rejection.Kind)
}

func TestValidateRequestSieveScripts(t *testing.T) {
	t.Parallel()
	const using = `"urn:ietf:params:jmap:sieve"`
	set := func(arguments string) string {
		return request(using, call("SieveScript/set", `{"accountId":"acc-ana",`+arguments+`}`))
	}
	t.Run("collects the blobs and the creates", func(t *testing.T) {
		t.Parallel()
		checked, err := webmail.ValidateRequest([]byte(set(
			`"create":{"a":{"name":"x","blobId":"blob1"},"b":{"name":"y","blobId":"blob2"}},"update":{"s1":{"blobId":"blob3"}},"destroy":["s2"]`)),
			webmail.Access{AccountID: accountID}, address, webmail.Limits{})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"blob1", "blob2", "blob3"}, checked.SieveBlobIDs)
		assert.Equal(t, 2, checked.SieveCreates)
	})
	t.Run("renaming needs no blob", func(t *testing.T) {
		t.Parallel()
		checked, err := webmail.ValidateRequest([]byte(set(`"update":{"s1":{"name":"z"}},"onSuccessActivateScript":"s1"`)),
			webmail.Access{AccountID: accountID}, address, webmail.Limits{})
		require.NoError(t, err)
		assert.Empty(t, checked.SieveBlobIDs)
		assert.Zero(t, checked.SieveCreates)
	})
	t.Run("a repeated blobId is read one way", func(t *testing.T) {
		t.Parallel()
		checked, err := webmail.ValidateRequest([]byte(set(`"create":{"a":{"blobId":"good","blobId":"other"}}`)),
			webmail.Access{AccountID: accountID}, address, webmail.Limits{})
		require.NoError(t, err)
		assert.Equal(t, 1, countOccurrences(string(checked.Body), "blobId"))
		assert.Len(t, checked.SieveBlobIDs, 1)
	})
	for name, arguments := range map[string]string{
		"a reference in create":     `"#create":{}`,
		"a reference in update":     `"#update":{}`,
		"a reference to a blob":     `"create":{"a":{"#blobId":{"resultOf":"c","name":"Blob/upload","path":"/x"}}}`,
		"a look-alike blob key":     `"create":{"a":{"blobIdx":"b"}}`,
		"a blob that is not an ID":  `"create":{"a":{"blobId":"../etc"}}`,
		"a blob that is a number":   `"create":{"a":{"blobId":1}}`,
		"too many creates":          `"create":{"a":{},"b":{},"c":{},"d":{},"e":{}}`,
		"an update with a wrong id": `"update":{"s1":{"blobId":""}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := webmail.ValidateRequest([]byte(set(arguments)), webmail.Access{AccountID: accountID}, address, webmail.Limits{})
			rejection, ok := webmail.AsRejection(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, webmail.RejectSieveScript, rejection.Kind)
		})
	}
	for name, arguments := range map[string]string{
		"create not an object": `"create":[]`,
		"script not an object": `"create":{"a":1}`,
		"update not an object": `"update":1`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := webmail.ValidateRequest([]byte(set(arguments)), webmail.Access{AccountID: accountID}, address, webmail.Limits{})
			rejection, ok := webmail.AsRejection(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, webmail.RejectNotRequest, rejection.Kind)
		})
	}
}

func countOccurrences(text, part string) int {
	count := 0
	for i := 0; i+len(part) <= len(text); i++ {
		if text[i:i+len(part)] == part {
			count++
		}
	}
	return count
}

const sharedUpstreamSession = `{
  "capabilities": {"urn:ietf:params:jmap:core": {}, "urn:ietf:params:jmap:mail": {}, "urn:ietf:params:jmap:sieve": {}},
  "accounts": {
    "acc-ana": {"name": "ana@acme.test", "isPersonal": true, "accountCapabilities": {"urn:ietf:params:jmap:mail": {}, "urn:ietf:params:jmap:sieve": {"maxSizeScript": 1048576, "maxNumberScripts": 100, "maxNumberRedirects": 5, "externalLists": ["x"]}}},
    "acc-team": {"name": "Team@acme.test", "isPersonal": false, "accountCapabilities": {"urn:ietf:params:jmap:mail": {}, "urn:ietf:params:jmap:sieve": {}}},
    "acc-news": {"name": "news@acme.test", "isPersonal": false, "accountCapabilities": {"urn:ietf:params:jmap:mail": {}}},
    "acc-ungranted": {"name": "other@acme.test", "isPersonal": false, "accountCapabilities": {"urn:ietf:params:jmap:mail": {}}}
  },
  "primaryAccounts": {"urn:ietf:params:jmap:mail": "acc-ana"},
  "apiUrl": "http://stalwart:8080/jmap/",
  "downloadUrl": "http://stalwart:8080/jmap/download/{accountId}/{blobId}/{name}?accept={type}",
  "uploadUrl": "http://stalwart:8080/jmap/upload/{accountId}/"
}`

func TestRewriteSessionWithSharedAccounts(t *testing.T) {
	t.Parallel()
	shared := []webmail.SharedAccount{
		{Address: "team@acme.test", Write: true},
		{Address: "news@acme.test", Write: false},
		{Address: "gone@acme.test", Write: true}, // granted, but Stalwart does not list it
	}
	session, err := webmail.RewriteSession([]byte(sharedUpstreamSession), address, "https://api.example.test/jmap", webmail.Limits{}, shared)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"acc-team": true, "acc-news": false}, session.Shared)
	assert.Equal(t, webmail.Access{AccountID: "acc-ana", Shared: session.Shared}, session.Access())

	var rewritten struct {
		Accounts map[string]struct {
			IsReadOnly   bool                       `json:"isReadOnly"`
			IsPersonal   bool                       `json:"isPersonal"`
			Capabilities map[string]json.RawMessage `json:"accountCapabilities"`
		} `json:"accounts"`
	}
	require.NoError(t, json.Unmarshal(session.Body, &rewritten))
	require.Len(t, rewritten.Accounts, 3, "the ungranted account is hidden")
	assert.NotContains(t, rewritten.Accounts, "acc-ungranted")
	team, news := rewritten.Accounts["acc-team"], rewritten.Accounts["acc-news"]
	assert.False(t, team.IsReadOnly)
	assert.True(t, news.IsReadOnly)
	assert.False(t, team.IsPersonal)
	assert.Contains(t, team.Capabilities, webmail.CapabilityMail)
	assert.NotContains(t, team.Capabilities, webmail.CapabilitySieve, "Sieve is for the own account only")

	var sieve map[string]any
	require.NoError(t, json.Unmarshal(rewritten.Accounts["acc-ana"].Capabilities[webmail.CapabilitySieve], &sieve))
	assert.EqualValues(t, webmail.MaxSieveScriptBytes, sieve["maxSizeScript"], "a higher upstream limit is lowered")
	assert.EqualValues(t, webmail.MaxSieveScripts, sieve["maxNumberScripts"])
	assert.EqualValues(t, 0, sieve["maxNumberRedirects"])
	assert.NotContains(t, sieve, "externalLists")
}

func TestRewriteSessionKeepsAGrantReadOnlyWhenStalwartDoes(t *testing.T) {
	t.Parallel()
	upstream := `{"capabilities":{"urn:ietf:params:jmap:core":{}},"accounts":{"a":{"name":"ana@acme.test"},"t":{"name":"team@acme.test","isReadOnly":true}},` +
		`"primaryAccounts":{"urn:ietf:params:jmap:mail":"a"},"apiUrl":"u","downloadUrl":"d"}`
	session, err := webmail.RewriteSession([]byte(upstream), address, "https://x/jmap", webmail.Limits{}, []webmail.SharedAccount{{Address: "team@acme.test", Write: true}})
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"t": false}, session.Shared, "the narrower of the grant and the server wins")
}

func TestFingerprint(t *testing.T) {
	t.Parallel()
	read := []webmail.SharedAccount{{Address: "a@x.test"}, {Address: "B@x.test"}}
	assert.Equal(t, webmail.Fingerprint(read), webmail.Fingerprint([]webmail.SharedAccount{{Address: "b@x.test"}, {Address: "a@x.test"}}), "order and case do not matter")
	assert.NotEqual(t, webmail.Fingerprint(read), webmail.Fingerprint(read[:1]), "a revoked grant changes it")
	assert.NotEqual(t, webmail.Fingerprint(read), webmail.Fingerprint([]webmail.SharedAccount{{Address: "a@x.test", Write: true}, {Address: "b@x.test"}}), "a changed right changes it")
	assert.Empty(t, webmail.Fingerprint(nil))
}
