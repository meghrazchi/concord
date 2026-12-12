package webmail_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/webmail"
)

const (
	accountID = "acc-ana"
	address   = "ana@acme.test"
)

func call(method, args string) string { return `["` + method + `",` + args + `,"c1"]` }

func request(using string, calls ...string) string {
	return `{"using":[` + using + `],"methodCalls":[` + strings.Join(calls, ",") + `]}`
}

const mailCapability = `"urn:ietf:params:jmap:mail"`

func TestValidateRequestAccepts(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"a read":                    request(mailCapability, call("Email/query", `{"accountId":"acc-ana","limit":10}`)),
		"echo without account":      request(`"urn:ietf:params:jmap:core"`, call("Core/echo", `{"x":1}`)),
		"a copy within the account": request(mailCapability, call("Email/copy", `{"accountId":"acc-ana","fromAccountId":"acc-ana"}`)),
		"a submission as the mailbox": request(`"urn:ietf:params:jmap:submission"`,
			call("EmailSubmission/set", `{"accountId":"acc-ana","create":{"s":{"emailId":"e","envelope":{"mailFrom":{"email":" ANA@acme.test "}}}}}`)),
		"a submission without create": request(`"urn:ietf:params:jmap:submission"`, call("EmailSubmission/set", `{"accountId":"acc-ana","destroy":["s"]}`)),
		"a null create":               request(`"urn:ietf:params:jmap:submission"`, call("EmailSubmission/set", `{"accountId":"acc-ana","create":null}`)),
		"created ids":                 `{"using":[],"methodCalls":[` + call("Mailbox/get", `{"accountId":"acc-ana"}`) + `],"createdIds":{"a":"b"}}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			forward, err := validate([]byte(body), webmail.Limits{})
			require.NoError(t, err)
			assert.True(t, json.Valid(forward))
		})
	}
}

func TestValidateRequestRefuses(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		body string
		kind webmail.RejectionKind
	}{
		"not json":            {`{`, webmail.RejectNotRequest},
		"a json array":        {`[]`, webmail.RejectNotRequest},
		"no calls":            {request(mailCapability), webmail.RejectNotRequest},
		"call is not triple":  {request(mailCapability, `["Email/get",{}]`), webmail.RejectNotRequest},
		"name is not text":    {request(mailCapability, `[1,{"accountId":"acc-ana"},"c"]`), webmail.RejectNotRequest},
		"arguments null":      {request(mailCapability, `["Email/get",null,"c"]`), webmail.RejectNotRequest},
		"arguments array":     {request(mailCapability, `["Email/get",[],"c"]`), webmail.RejectNotRequest},
		"call id not text":    {request(mailCapability, `["Email/get",{"accountId":"acc-ana"},1]`), webmail.RejectNotRequest},
		"unknown method":      {request(mailCapability, call("Principal/get", `{"accountId":"acc-ana"}`)), webmail.RejectUnknownMethod},
		"identity set":        {request(mailCapability, call("Identity/set", `{"accountId":"acc-ana"}`)), webmail.RejectUnknownMethod},
		"unknown capability":  {request(`"urn:ietf:params:jmap:contacts"`, call("Email/get", `{"accountId":"acc-ana"}`)), webmail.RejectUnknownCapability},
		"other account":       {request(mailCapability, call("Email/get", `{"accountId":"acc-bob"}`)), webmail.RejectWrongAccount},
		"account of a number": {request(mailCapability, call("Email/get", `{"accountId":1}`)), webmail.RejectWrongAccount},
		"other source":        {request(mailCapability, call("Email/copy", `{"accountId":"acc-ana","fromAccountId":"acc-bob"}`)), webmail.RejectWrongAccount},
		"account reference":   {request(mailCapability, call("Email/get", `{"#accountId":{}}`)), webmail.RejectWrongAccount},
		"source reference":    {request(mailCapability, call("Email/copy", `{"accountId":"acc-ana","#fromAccountId":{}}`)), webmail.RejectWrongAccount},
		"foreign sender": {request(mailCapability,
			call("EmailSubmission/set", `{"accountId":"acc-ana","create":{"s":{"envelope":{"mailFrom":{"email":"ceo@acme.test"}}}}}`)), webmail.RejectForeignSender},
		"sender suffix": {request(mailCapability,
			call("EmailSubmission/set", `{"accountId":"acc-ana","create":{"s":{"envelope":{"mailFrom":{"email":"ana@acme.test.evil"}}}}}`)), webmail.RejectForeignSender},
		"envelope not object": {request(mailCapability,
			call("EmailSubmission/set", `{"accountId":"acc-ana","create":{"s":{"envelope":[]}}}`)), webmail.RejectNotRequest},
		"submission not object": {request(mailCapability,
			call("EmailSubmission/set", `{"accountId":"acc-ana","create":{"s":1}}`)), webmail.RejectNotRequest},
		"create not object": {request(mailCapability,
			call("EmailSubmission/set", `{"accountId":"acc-ana","create":[]}`)), webmail.RejectNotRequest},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			forward, err := validate([]byte(tc.body), webmail.Limits{})
			require.Error(t, err)
			assert.Nil(t, forward)
			rejection, ok := webmail.AsRejection(err)
			require.True(t, ok)
			assert.Equal(t, tc.kind, rejection.Kind)
			assert.Contains(t, rejection.Error(), string(tc.kind))
		})
	}
}

func TestValidateRequestLimits(t *testing.T) {
	t.Parallel()
	limits := webmail.Limits{MaxRequestBytes: 300, MaxMethodCalls: 2}
	one := call("Mailbox/get", `{"accountId":"acc-ana"}`)

	_, err := validate([]byte(request(mailCapability, one, one)), limits)
	require.NoError(t, err, "at the call limit")
	_, err = validate([]byte(request(mailCapability, one, one, one)), limits)
	rejection, _ := webmail.AsRejection(err)
	require.NotNil(t, rejection)
	assert.Equal(t, webmail.RejectTooManyCalls, rejection.Kind)

	_, err = validate([]byte(request(mailCapability, one)+strings.Repeat(" ", 300)), limits)
	rejection, _ = webmail.AsRejection(err)
	require.NotNil(t, rejection)
	assert.Equal(t, webmail.RejectTooLarge, rejection.Kind)

	defaults := webmail.Limits{}.WithDefaults()
	assert.Equal(t, int64(webmail.DefaultMaxRequestBytes), defaults.MaxRequestBytes)
	assert.Equal(t, webmail.DefaultMaxMethodCalls, defaults.MaxMethodCalls)
	_, ok := webmail.AsRejection(assert.AnError)
	assert.False(t, ok)
}

func TestValidateRequestForwardsOneReadingOfRepeatedKeys(t *testing.T) {
	t.Parallel()
	body := request(mailCapability, call("Email/get", `{"accountId":"acc-bob","accountId":"acc-ana"}`))
	forward, err := validate([]byte(body), webmail.Limits{})
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(forward), "accountId"))
	assert.Contains(t, string(forward), "acc-ana")

	body = request(`"urn:ietf:params:jmap:submission"`, call("EmailSubmission/set",
		`{"accountId":"acc-ana","create":{"s":{"envelope":{"mailFrom":{"email":"ceo@acme.test","email":"ana@acme.test"}},"emailId":"a","emailId":"b"}}}`))
	forward, err = validate([]byte(body), webmail.Limits{})
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(forward), "emailId"))
	assert.Equal(t, 1, strings.Count(string(forward), `"email"`))
}

const upstreamSession = `{
  "capabilities": {
    "urn:ietf:params:jmap:core": {"maxSizeRequest": 50, "maxCallsInRequest": 4, "maxObjectsInGet": 500},
    "urn:ietf:params:jmap:mail": {},
    "urn:ietf:params:jmap:sieve": {}
  },
  "accounts": {
    "acc-ana": {"name": "ana@acme.test", "isPersonal": true, "accountCapabilities": {"urn:ietf:params:jmap:mail": {"x": 1}, "urn:ietf:params:jmap:sieve": {}}},
    "acc-other": {"name": "other", "accountCapabilities": {}}
  },
  "primaryAccounts": {"urn:ietf:params:jmap:mail": "acc-ana", "urn:ietf:params:jmap:sieve": "acc-ana", "urn:ietf:params:jmap:submission": "acc-other"},
  "username": "internal-name",
  "apiUrl": "http://stalwart:8080/jmap/",
  "downloadUrl": "http://stalwart:8080/jmap/download/{accountId}/{blobId}/{name}?accept={type}",
  "uploadUrl": "http://stalwart:8080/jmap/upload/{accountId}/",
  "eventSourceUrl": "http://stalwart:8080/jmap/eventsource/",
  "state": "s1",
  "extra": "dropped"
}`

func TestRewriteSession(t *testing.T) {
	t.Parallel()
	session, err := webmail.RewriteSession([]byte(upstreamSession), address, "https://api.example.test/jmap", webmail.Limits{MaxRequestBytes: 1000, MaxMethodCalls: 8}, nil)
	require.NoError(t, err)
	assert.Equal(t, "acc-ana", session.AccountID)
	assert.Equal(t, "http://stalwart:8080/jmap/", session.APIURL)
	assert.Equal(t, "http://stalwart:8080/jmap/download/{accountId}/{blobId}/{name}?accept={type}", session.DownloadURL)

	var rewritten map[string]any
	require.NoError(t, json.Unmarshal(session.Body, &rewritten))
	assert.Equal(t, "https://api.example.test/jmap/api", rewritten["apiUrl"])
	assert.Equal(t, "https://api.example.test/jmap/download/{accountId}/{blobId}/{name}?accept={type}", rewritten["downloadUrl"])
	assert.Equal(t, "https://api.example.test/jmap/upload/{accountId}", rewritten["uploadUrl"])
	assert.Equal(t, address, rewritten["username"])
	assert.Equal(t, "s1", rewritten["state"])
	assert.NotContains(t, rewritten, "extra")
	assert.NotContains(t, string(session.Body), "stalwart")
	assert.NotContains(t, string(session.Body), "acc-other")
	assert.Equal(t, map[string]any{"urn:ietf:params:jmap:mail": "acc-ana", "urn:ietf:params:jmap:sieve": "acc-ana"}, rewritten["primaryAccounts"])

	core := rewritten["capabilities"].(map[string]any)[webmail.CapabilityCore].(map[string]any)
	assert.EqualValues(t, 50, core["maxSizeRequest"], "a lower upstream limit is kept")
	assert.EqualValues(t, 4, core["maxCallsInRequest"])
	assert.EqualValues(t, 500, core["maxObjectsInGet"])
	account := rewritten["accounts"].(map[string]any)["acc-ana"].(map[string]any)
	accountCapabilities := account["accountCapabilities"].(map[string]any)
	assert.Equal(t, map[string]any{"x": float64(1)}, accountCapabilities["urn:ietf:params:jmap:mail"])
	sieve := accountCapabilities["urn:ietf:params:jmap:sieve"].(map[string]any)
	assert.EqualValues(t, 0, sieve["maxNumberRedirects"], "redirect is refused by the proxy, so it is not advertised")
	assert.EqualValues(t, webmail.MaxSieveScripts, sieve["maxNumberScripts"])
	assert.EqualValues(t, webmail.MaxSieveScriptBytes, sieve["maxSizeScript"])

	session, err = webmail.RewriteSession([]byte(upstreamSession), address, "https://x/jmap", webmail.Limits{MaxRequestBytes: 10, MaxMethodCalls: 2}, nil)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(session.Body, &rewritten))
	core = rewritten["capabilities"].(map[string]any)[webmail.CapabilityCore].(map[string]any)
	assert.EqualValues(t, 10, core["maxSizeRequest"], "the proxy's lower limit wins")
	assert.EqualValues(t, 2, core["maxCallsInRequest"])
}

func TestRewriteSessionRefusesASessionWithoutAMailAccount(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"not json":        `x`,
		"no primary":      `{"capabilities":{"urn:ietf:params:jmap:core":{}},"accounts":{"a":{}},"apiUrl":"u","downloadUrl":"d"}`,
		"no api url":      `{"capabilities":{"urn:ietf:params:jmap:core":{}},"accounts":{"a":{}},"primaryAccounts":{"urn:ietf:params:jmap:mail":"a"},"downloadUrl":"d"}`,
		"no download url": `{"capabilities":{"urn:ietf:params:jmap:core":{}},"accounts":{"a":{}},"primaryAccounts":{"urn:ietf:params:jmap:mail":"a"},"apiUrl":"u"}`,
		"no capabilities": `{"accounts":{"a":{}},"primaryAccounts":{"urn:ietf:params:jmap:mail":"a"},"apiUrl":"u","downloadUrl":"d"}`,
		"no core":         `{"capabilities":{"urn:ietf:params:jmap:mail":{}},"accounts":{"a":{}},"primaryAccounts":{"urn:ietf:params:jmap:mail":"a"},"apiUrl":"u","downloadUrl":"d"}`,
		"no accounts":     `{"capabilities":{"urn:ietf:params:jmap:core":{}},"primaryAccounts":{"urn:ietf:params:jmap:mail":"a"},"apiUrl":"u","downloadUrl":"d"}`,
		"account missing": `{"capabilities":{"urn:ietf:params:jmap:core":{}},"accounts":{"b":{}},"primaryAccounts":{"urn:ietf:params:jmap:mail":"a"},"apiUrl":"u","downloadUrl":"d"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := webmail.RewriteSession([]byte(body), address, "https://x/jmap", webmail.Limits{}, nil)
			require.ErrorIs(t, err, webmail.ErrNoMailAccount)
		})
	}
}

func TestValidBlobID(t *testing.T) {
	t.Parallel()
	for id, want := range map[string]bool{
		"": false, "abc": true, "A-b_9": true, "a/b": false, "..": false, "a b": false, "a%2F": false,
		"\x00": false, strings.Repeat("a", 255): true, strings.Repeat("a", 256): false,
	} {
		assert.Equal(t, want, webmail.ValidBlobID(id), id)
	}
}

func TestSafeFileName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"report.pdf":             "report.pdf",
		`a"b;c/d\e%f`:            "a_b_c_d_e_f",
		"line\r\nbreak":          "line__break",
		"ünï.txt":                "__n__.txt",
		"":                       "download",
		"...":                    "download",
		strings.Repeat("a", 200): strings.Repeat("a", 128),
	} {
		assert.Equal(t, want, webmail.SafeFileName(in))
	}
}

func FuzzValidateRequest(f *testing.F) {
	f.Add([]byte(request(mailCapability, call("Email/get", `{"accountId":"acc-ana"}`))))
	f.Add([]byte(request(`"urn:ietf:params:jmap:submission"`, call("EmailSubmission/set", `{"accountId":"acc-ana","create":{"s":{"envelope":{"mailFrom":{"email":"ana@acme.test"}}}}}`))))
	f.Add([]byte(`{"methodCalls":[["Email/get",{"accountId":"acc-bob","accountId":"acc-ana"},"c"]]}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		forward, err := validate(body, webmail.Limits{})
		if err != nil {
			require.Nil(t, forward)
			return
		}
		// Whatever is forwarded names no account but the mailbox's, in one
		// reading, and stays within the limits.
		var rebuilt struct {
			MethodCalls []json.RawMessage `json:"methodCalls"`
		}
		require.NoError(t, json.Unmarshal(forward, &rebuilt))
		require.LessOrEqual(t, len(rebuilt.MethodCalls), webmail.DefaultMaxMethodCalls)
		for _, raw := range rebuilt.MethodCalls {
			var triple []json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &triple))
			var arguments map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(triple[1], &arguments))
			for _, key := range []string{"accountId", "fromAccountId"} {
				if value, found := arguments[key]; found {
					assert.JSONEq(t, `"acc-ana"`, string(value))
				}
			}
			assert.NotContains(t, arguments, "#accountId")
		}
	})
}

func FuzzRewriteSession(f *testing.F) {
	f.Add([]byte(upstreamSession))
	f.Fuzz(func(t *testing.T, body []byte) {
		session, err := webmail.RewriteSession(body, address, "https://api.example.test/jmap", webmail.Limits{}, nil)
		if err != nil {
			return
		}
		require.True(t, json.Valid(session.Body))
		var rewritten struct {
			Accounts map[string]json.RawMessage `json:"accounts"`
			APIURL   string                     `json:"apiUrl"`
		}
		require.NoError(t, json.Unmarshal(session.Body, &rewritten))
		require.Len(t, rewritten.Accounts, 1, "only the mailbox's account is shown")
		require.Contains(t, rewritten.Accounts, session.AccountID)
		require.Equal(t, "https://api.example.test/jmap/api", rewritten.APIURL)
	})
}

func FuzzSafeFileName(f *testing.F) {
	f.Add("report.pdf")
	f.Add("a\"b\r\n/../c")
	f.Fuzz(func(t *testing.T, name string) {
		safe := webmail.SafeFileName(name)
		require.NotEmpty(t, safe)
		require.LessOrEqual(t, len(safe), 128+len("download"))
		for i := range len(safe) {
			c := safe[i]
			require.True(t, c >= 0x20 && c <= 0x7e && !strings.ContainsRune(`/\";%`, rune(c)), "%q", safe)
		}
		require.Equal(t, safe, webmail.SafeFileName(safe), "idempotent")
	})
}

// validate checks a request for the mailbox with no shared accounts and
// returns the body to forward, nil when it is refused.
func validate(body []byte, limits webmail.Limits) ([]byte, error) {
	checked, err := webmail.ValidateRequest(body, webmail.Access{AccountID: accountID}, address, limits)
	if err != nil {
		return nil, err
	}
	return checked.Body, nil
}
