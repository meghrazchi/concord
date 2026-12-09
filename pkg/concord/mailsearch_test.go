package concord

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSearchMail(t *testing.T) {
	t.Parallel()
	var queries []string
	hit := func(id string) map[string]any {
		return map[string]any{
			"mailbox_id": "mbx_1", "message_id": id, "thread_id": nil, "folder": "inbox", "from_name": nil,
			"from_address": "bo@sender.example", "subject": "hello", "received_at": "2026-12-01T10:00:00Z",
			"unread": true, "starred": false, "has_attachment": false, "size_bytes": 321,
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/mail/search", func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		switch r.URL.Query().Get("q") {
		case "foo:bar":
			problemJSON(w, 400, "INVALID_ARGUMENT", "unknown field")
		case "next":
			writeJSON(w, 200, map[string]any{"data": []any{hit("m2")}, "next_cursor": nil, "estimated_total": 2})
		default:
			cursor := ""
			if r.URL.Query().Get("cursor") == "" {
				cursor = "c2"
			}
			writeJSON(w, 200, map[string]any{"data": []any{hit("m1")}, "next_cursor": cursor, "estimated_total": 2})
		}
	})
	client, _ := newClient(t, mux)
	ctx := t.Context()

	page, err := client.SearchMail(ctx, "from:bo hello", &ListOptions{Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Data, 1)
	assert.Equal(t, "m1", page.Data[0].MessageID)
	assert.Equal(t, "bo@sender.example", *page.Data[0].FromAddress)
	assert.Nil(t, page.Data[0].ThreadID)
	require.NotNil(t, page.Data[0].ReceivedAt)
	assert.Equal(t, "c2", page.NextCursor)
	assert.Equal(t, "limit=1&q=from%3Abo+hello", queries[0], "the query is escaped")

	var seen []string
	for item, err := range client.SearchedMail(ctx, "a", nil) {
		require.NoError(t, err)
		seen = append(seen, item.MessageID)
	}
	assert.Equal(t, []string{"m1", "m1"}, seen, "the iterator follows the cursor")

	_, err = client.SearchMail(ctx, "foo:bar", nil)
	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, "INVALID_ARGUMENT", apiErr.Reason)
}
