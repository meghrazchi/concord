package dashboards

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAllBuild(t *testing.T) {
	uids := map[string]bool{}
	for _, s := range All() {
		if !strings.HasPrefix(s.UID, "concord-") || uids[s.UID] {
			t.Errorf("UID %q must be unique and start with concord-", s.UID)
		}
		uids[s.UID] = true
		for _, r := range s.Rows {
			for _, p := range r.Panels {
				if p.Title == "" || p.Unit == "" || len(p.Queries) == 0 {
					t.Errorf("%s / %s: panel %q needs a title, a unit and a query", s.UID, r.Title, p.Title)
				}
			}
		}
		d, err := Build(s)
		if err != nil {
			t.Fatalf("%s: %v", s.UID, err)
		}
		b, err := json.Marshal(d)
		if err != nil {
			t.Fatalf("%s: %v", s.UID, err)
		}
		if !strings.Contains(string(b), `"uid":"${datasource}"`) {
			t.Errorf("%s: panels must use the datasource variable", s.UID)
		}
	}
	for _, svc := range []string{"concord-core", "concord-api", "concord-smtp", "concord-worker", "concord-mcp", "concord-deliverability"} {
		if !uids[svc] {
			t.Errorf("no dashboard %s", svc)
		}
	}
}

func TestPanelIDsUnique(t *testing.T) {
	for _, s := range All() {
		d, err := Build(s)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[uint32]bool{}
		for _, p := range d.Panels {
			var id *uint32
			switch {
			case p.Panel != nil:
				id = p.Panel.Id
			case p.RowPanel != nil:
				id = &p.RowPanel.Id
			}
			if id == nil || seen[*id] {
				t.Errorf("%s: panel id missing or repeated", s.UID)
				continue
			}
			seen[*id] = true
		}
	}
}
