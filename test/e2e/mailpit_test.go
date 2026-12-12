//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// mailpitWait is how long a message may take from acceptance to Mailpit
// (queue, worker, DKIM signing, relay).
const mailpitWait = 60 * time.Second

// mailpitPollInterval is the pause between two searches.
const mailpitPollInterval = time.Second

// searchMailpit returns the IDs of the messages matching query (Mailpit
// search syntax), newest first.
func searchMailpit(t *testing.T, stack env, query string) []string {
	t.Helper()
	code, body, _ := call(t, http.MethodGet, stack.mailpit+"/api/v1/search?query="+url.QueryEscape(query), "", nil, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	var result struct {
		Messages []struct {
			ID string `json:"ID"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(body, &result))
	ids := make([]string, 0, len(result.Messages))
	for _, message := range result.Messages {
		ids = append(ids, message.ID)
	}
	return ids
}

// waitForMailpitMessage polls until a message with subject is in Mailpit and
// returns its ID.
func waitForMailpitMessage(t *testing.T, stack env, subject string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), mailpitWait)
	defer cancel()
	for {
		if ids := searchMailpit(t, stack, `subject:"`+subject+`"`); len(ids) > 0 {
			return ids[0]
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%q did not reach Mailpit within %s", subject, mailpitWait)
		case <-time.After(mailpitPollInterval):
		}
	}
}

// rawMailpitMessage returns the message exactly as Mailpit received it,
// headers and body.
func rawMailpitMessage(t *testing.T, stack env, id string) []byte {
	t.Helper()
	code, body, _ := call(t, http.MethodGet, stack.mailpit+"/api/v1/message/"+id+"/raw", "", nil, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	return body
}
