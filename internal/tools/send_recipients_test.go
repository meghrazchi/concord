package tools_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
)

// indirectionNameParts are fragments of argument names that would let a tool
// derive recipients from existing mail ("reply to the sender of message X").
// Recipients must come only from the tool's own explicit address lists.
var indirectionNameParts = []string{
	"message_id", "thread", "reply", "forward", "original", "source", "sender", "in_reply", "mailbox", "contact", "audience",
}

// recipientNameParts mark arguments that carry recipients; they must be
// bounded lists of address strings. Short names match exactly.
var recipientNameParts = []string{"to", "cc", "bcc", "recipient", "address", "email"}

// recipientArgumentProblems lists how the input schema of a send tool breaks
// the explicit-recipient rule (mcp-tools skill rule 4, THREAT_MODEL T8).
func recipientArgumentProblems(t *testing.T, tool tools.Tool) []string {
	t.Helper()
	var schema struct {
		Properties map[string]struct {
			Type     string `json:"type"`
			MaxItems *int   `json:"maxItems"`
			Items    *struct {
				Type      string `json:"type"`
				MaxLength *int   `json:"maxLength"`
			} `json:"items"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(tool.InputSchema, &schema))
	var problems []string
	for name, prop := range schema.Properties {
		for _, part := range indirectionNameParts {
			if strings.Contains(name, part) {
				problems = append(problems, name+": recipients must not be derived from mail ("+part+")")
			}
		}
		isRecipientArgument := slices.ContainsFunc(recipientNameParts, func(part string) bool {
			return name == part || (len(part) > 3 && strings.Contains(name, part))
		})
		if !isRecipientArgument {
			continue
		}
		explicitList := prop.Type == "array" && prop.MaxItems != nil &&
			prop.Items != nil && prop.Items.Type == "string" && prop.Items.MaxLength != nil
		if !explicitList {
			problems = append(problems, name+": a recipient argument must be a bounded array of address strings")
		}
	}
	return problems
}

func TestSendToolsTakeExplicitRecipientsOnly(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	sendTools := 0
	for _, tool := range testEnv.reg.Tools() {
		if tool.Risk != tools.RiskSend {
			continue
		}
		sendTools++
		assert.Empty(t, recipientArgumentProblems(t, tool), tool.Name)
		assert.NotNil(t, tool.Confirmation, "%s asks for confirmation above %d recipients", tool.Name, tools.ConfirmRecipientThreshold)
	}
	assert.Positive(t, sendTools, "the registry has at least one send tool")
}

func TestRecipientArgumentCheckRejectsIndirection(t *testing.T) {
	t.Parallel()
	list := `{"type":"array","maxItems":5,"items":{"type":"string","maxLength":320,"description":"d"},"description":"d"}`
	cases := map[string]struct {
		properties string
		want       string
	}{
		"explicit lists":         {`{"to":` + list + `,"cc":` + list + `}`, ""},
		"reply to message":       {`{"reply_to_message_id":{"type":"string","maxLength":9,"description":"d"}}`, "reply"},
		"thread":                 {`{"thread_id":{"type":"string","maxLength":9,"description":"d"}}`, "thread"},
		"forward":                {`{"forward_of":{"type":"string","maxLength":9,"description":"d"}}`, "forward"},
		"reply all":              {`{"reply_all":{"type":"boolean","description":"d"}}`, "reply"},
		"recipient as string":    {`{"to":{"type":"string","maxLength":320,"description":"d"}}`, "bounded array"},
		"unbounded recipients":   {`{"to":{"type":"array","items":{"type":"string","maxLength":320},"description":"d"}}`, "bounded array"},
		"recipients as objects":  {`{"bcc":{"type":"array","maxItems":5,"items":{"type":"object"},"description":"d"}}`, "bounded array"},
		"free-form recipients":   {`{"recipients":{"type":"string","maxLength":900,"description":"d"}}`, "bounded array"},
		"address as plain field": {`{"email_address":{"type":"string","maxLength":320,"description":"d"}}`, "bounded array"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tool := tools.Tool{InputSchema: json.RawMessage(`{"properties":` + tc.properties + `}`)}
			problems := strings.Join(recipientArgumentProblems(t, tool), "; ")
			if tc.want == "" {
				assert.Empty(t, problems)
				return
			}
			assert.Contains(t, problems, tc.want)
		})
	}
}

func TestSendRefusesRecipientsFromHeaders(t *testing.T) {
	t.Parallel()
	for _, header := range []string{"To", "cc", "BCC"} {
		t.Run(header, func(t *testing.T) {
			t.Parallel()
			testEnv := newEnv(t, nil)
			res := testEnv.invoke(t, "send.transactional",
				sendArgs(`["a@example.net"]`, `,"headers":{"`+header+`":"victim@example.net"}`))
			require.True(t, res.IsError)
			assert.Equal(t, reason.InvalidArgument, res.Reason)
			assert.Contains(t, res.Fix, "to, cc and bcc arguments only")
			assert.Empty(t, testEnv.fake.Sends())
		})
	}
}
