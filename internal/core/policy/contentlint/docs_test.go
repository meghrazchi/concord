package contentlint_test

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/meghrazchi/concord/internal/core/policy/contentlint"
)

// TestRulesDocumented keeps the rules table in docs/DELIVERABILITY.md §3 in
// step with the rule table: every code with its weight, and nothing else.
func TestRulesDocumented(t *testing.T) {
	t.Parallel()
	doc, err := os.ReadFile("../../../../docs/DELIVERABILITY.md")
	if err != nil {
		t.Fatalf("read docs: %v", err)
	}
	documented := map[string]string{}
	for line := range strings.SplitSeq(string(doc), "\n") {
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 4 {
			continue
		}
		code := strings.Trim(strings.TrimSpace(cells[1]), "`")
		if _, ok := contentlint.Lookup(contentlint.Code(code)); ok {
			documented[code] = strings.TrimSpace(cells[2])
		}
	}
	rules := contentlint.Rules()
	if len(documented) != len(rules) {
		t.Errorf("docs list %d rules, the lint has %d", len(documented), len(rules))
	}
	for _, r := range rules {
		want := strconv.FormatFloat(r.Weight, 'f', -1, 64)
		if got, ok := documented[string(r.Code)]; !ok || got != want {
			t.Errorf("%s: documented weight %q, want %q", r.Code, got, want)
		}
	}
}
