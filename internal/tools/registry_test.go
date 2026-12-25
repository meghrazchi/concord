package tools_test

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/tools"
)

var update = flag.Bool("update", false, "rewrite golden files")

var (
	emptyInput  = json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false}`)
	emptyOutput = json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object"}`)
)

func nopHandler(context.Context, tools.Call, json.RawMessage) (any, error) { return struct{}{}, nil }

func validTool() tools.Tool {
	return tools.Tool{
		Name: "test.do_thing", Title: "Do", Description: "Does a thing.", Scope: "x:read", Risk: tools.RiskRead,
		InputSchema: emptyInput, OutputSchema: emptyOutput, Handler: nopHandler,
	}
}

func schema(props string) json.RawMessage {
	return json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object",` +
		`"additionalProperties":false,"properties":` + props + `}`)
}

func TestNewRegistryRejects(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*tools.Tool){
		"bad name":             func(tt *tools.Tool) { tt.Name = "NoDots" },
		"missing title":        func(tt *tools.Tool) { tt.Title = " " },
		"missing scope":        func(tt *tools.Tool) { tt.Scope = "" },
		"bad risk":             func(tt *tools.Tool) { tt.Risk = "delete" },
		"missing handler":      func(tt *tools.Tool) { tt.Handler = nil },
		"missing input schema": func(tt *tools.Tool) { tt.InputSchema = nil },
		"invalid json":         func(tt *tools.Tool) { tt.InputSchema = json.RawMessage(`{`) },
		"old draft": func(tt *tools.Tool) {
			tt.InputSchema = json.RawMessage(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object"}`)
		},
		"not an object": func(tt *tools.Tool) {
			tt.OutputSchema = json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"string"}`)
		},
		"open input":       func(tt *tools.Tool) { tt.InputSchema = emptyOutput },
		"unbounded string": func(tt *tools.Tool) { tt.InputSchema = schema(`{"a":{"type":"string","description":"d"}}`) },
		"unbounded array": func(tt *tools.Tool) {
			tt.InputSchema = schema(`{"a":{"type":"array","items":{"type":"string","maxLength":1},"description":"d"}}`)
		},
		"unbounded item": func(tt *tools.Tool) {
			tt.InputSchema = schema(`{"a":{"type":"array","maxItems":1,"items":{"type":"string"},"description":"d"}}`)
		},
		"unbounded number": func(tt *tools.Tool) {
			tt.InputSchema = schema(`{"a":{"type":"number","minimum":0,"description":"d"}}`)
		},
		"unbounded integer": func(tt *tools.Tool) {
			tt.InputSchema = schema(`{"a":{"type":"integer","maximum":9,"description":"d"}}`)
		},
		"undescribed property": func(tt *tools.Tool) { tt.InputSchema = schema(`{"a":{"type":"boolean"}}`) },
		"open object": func(tt *tools.Tool) {
			tt.InputSchema = schema(`{"a":{"type":"object","additionalProperties":{"type":"string","maxLength":1},"description":"d"}}`)
		},
		"unbounded map value": func(tt *tools.Tool) {
			tt.InputSchema = schema(`{"a":{"type":"object","maxProperties":1,"additionalProperties":{"type":"string"},"description":"d"}}`)
		},
		"unresolvable ref":      func(tt *tools.Tool) { tt.InputSchema = schema(`{"a":{"$ref":"#/nope","description":"d"}}`) },
		"bad output schema doc": func(tt *tools.Tool) { tt.OutputSchema = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tt := validTool()
			mutate(&tt)
			_, err := tools.NewRegistry(tt)
			require.Error(t, err)
		})
	}

	t.Run("bounded numbers accepted", func(t *testing.T) {
		t.Parallel()
		tt := validTool()
		tt.InputSchema = schema(`{"a":{"type":"number","minimum":0,"maximum":1,"description":"d"},` +
			`"b":{"type":"integer","exclusiveMinimum":0,"exclusiveMaximum":10,"description":"d"},` +
			`"c":{"type":"integer","enum":[1,2],"description":"d"}}`)
		_, err := tools.NewRegistry(tt)
		require.NoError(t, err)
	})

	t.Run("duplicate API name", func(t *testing.T) {
		t.Parallel()
		a, b := validTool(), validTool()
		b.Name = "test.do_thing"
		_, err := tools.NewRegistry(a, b)
		require.ErrorContains(t, err, "duplicate")
	})
}

func TestRegistryQueries(t *testing.T) {
	t.Parallel()
	reg, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)

	names := make([]string, 0, 6)
	for _, tt := range reg.Tools() {
		names = append(names, tt.Name)
		assert.True(t, tt.Risk.Valid())
	}
	assert.Equal(t, []string{
		"audiences.list", "audit.list", "campaigns.create_draft", "campaigns.get", "campaigns.list", "contacts.get", "contacts.list", "contacts.upsert", "credits.get",
		"deliverability.dmarc_summary", "deliverability.health", "deliverability.tls_summary",
		"domains.apply_dns", "domains.dispute_open", "domains.get", "domains.get_dns_plan", "domains.rotate_dkim", "domains.update_settings", "domains.verify_dns",
		"emails.search",
		"inbox.create_alias", "inbox.create_mailbox", "inbox.list_aliases", "inbox.list_inbound_routes", "inbox.list_mailboxes",
		"messages.get_status", "messages.lint", "schedules.cancel", "schedules.create", "schedules.list", "send.transactional", "settings.get", "settings.list", "settings.update", "suppressions.check", "templates.validate", "usage.get",
	}, names)
	assert.Equal(t, []string{
		"analytics:read", "audit:read", "campaign:draft", "campaign:read", "contact:read", "contact:write", "credits:read", "dns:read", "dns:write", "inbox:read", "inbox:write", "mail:search", "send:read", "send:tx", "settings:read", "settings:write", "suppression:read",
		"template:write", "usage:read",
	}, reg.Scopes())

	tt, ok := reg.Lookup("send_transactional")
	require.True(t, ok)
	assert.Equal(t, "send.transactional", tt.Name)
	assert.Equal(t, "send_transactional", tt.APIName())
	_, ok = reg.Lookup("send")
	assert.False(t, ok)

	visible := reg.Visible(tools.Principal{Scopes: []string{"dns:read", "unrelated"}})
	require.Len(t, visible, 3)
	assert.Equal(t, "domains.get", visible[0].Name)
	assert.Empty(t, reg.Visible(tools.Principal{}), "default deny")

	for _, p := range tools.Planned {
		_, registered := reg.Lookup(p)
		assert.False(t, registered, "%s is planned, not registered", p)
	}
}

func TestExportGolden(t *testing.T) {
	t.Parallel()
	reg, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)
	for _, f := range []tools.Format{tools.FormatAnthropic, tools.FormatOpenAI, tools.FormatJSONSchema} {
		t.Run(string(f), func(t *testing.T) {
			t.Parallel()
			got, err := tools.Export(f, reg.Tools())
			require.NoError(t, err)
			path := filepath.Join("testdata", string(f)+".golden")
			if *update {
				require.NoError(t, os.WriteFile(path, got, 0o600))
			}
			want, err := os.ReadFile(path)
			require.NoError(t, err, "run go test -update to create the golden file")
			assert.Equal(t, string(want), string(got))
			assert.True(t, json.Valid(got))
		})
	}
	_, err = tools.Export("yaml", reg.Tools())
	require.ErrorIs(t, err, tools.ErrUnknownFormat)
}

func TestParseFormat(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]tools.Format{"": tools.FormatAnthropic, "openai": tools.FormatOpenAI, "jsonschema": tools.FormatJSONSchema} {
		got, err := tools.ParseFormat(in)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	_, err := tools.ParseFormat("ANTHROPIC")
	require.ErrorIs(t, err, tools.ErrUnknownFormat)
}
