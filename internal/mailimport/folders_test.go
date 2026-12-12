package mailimport

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRoleOf(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		folder FolderInfo
		want   Role
	}{
		{"special-use sent", FolderInfo{Name: "Verzonden", Attributes: []string{`\Sent`}}, RoleSent},
		{"special-use is case-insensitive", FolderInfo{Name: "X", Attributes: []string{`\TRASH`}}, RoleTrash},
		{"special-use beats the name", FolderInfo{Name: "Trash", Attributes: []string{`\Junk`}}, RoleJunk},
		{"special-use drafts", FolderInfo{Name: "Entwürfe", Attributes: []string{`\HasNoChildren`, `\Drafts`}}, RoleDrafts},
		{"special-use archive", FolderInfo{Name: "Old", Attributes: []string{`\Archive`}}, RoleArchive},
		{"gmail all mail is the archive", FolderInfo{Name: "[Gmail]/Alle Nachrichten", Attributes: []string{`\All`}}, RoleArchive},
		{"inbox", FolderInfo{Name: "INBOX"}, RoleInbox},
		{"inbox lower case", FolderInfo{Name: "inbox"}, RoleInbox},
		{"gmail sent mail by name", FolderInfo{Name: "[Gmail]/Sent Mail"}, RoleSent},
		{"gmail drafts by name", FolderInfo{Name: "[Gmail]/Drafts"}, RoleDrafts},
		{"gmail spam by name", FolderInfo{Name: "[Gmail]/Spam"}, RoleJunk},
		{"gmail bin by name", FolderInfo{Name: "[Gmail]/Bin"}, RoleTrash},
		{"gmail trash by name", FolderInfo{Name: "[Gmail]/Trash"}, RoleTrash},
		{"google mail namespace", FolderInfo{Name: "[Google Mail]/Sent Mail"}, RoleSent},
		{"gmail all mail by name", FolderInfo{Name: "[Gmail]/All Mail"}, RoleArchive},
		{"microsoft 365 sent items", FolderInfo{Name: "Sent Items"}, RoleSent},
		{"microsoft 365 deleted items", FolderInfo{Name: "Deleted Items"}, RoleTrash},
		{"microsoft 365 junk email", FolderInfo{Name: "Junk Email"}, RoleJunk},
		{"microsoft 365 archive", FolderInfo{Name: "Archive"}, RoleArchive},
		{"microsoft 365 drafts", FolderInfo{Name: "Drafts"}, RoleDrafts},
		{"namespaced sent", FolderInfo{Name: "INBOX.Sent", Delimiter: '.'}, RoleSent},
		{"namespaced with slash", FolderInfo{Name: "INBOX/Drafts", Delimiter: '/'}, RoleDrafts},
		{"a subfolder named sent is not the sent folder", FolderInfo{Name: "Projects/Sent", Delimiter: '/'}, RoleNone},
		{"user folder", FolderInfo{Name: "Taxes 2025"}, RoleNone},
		{"gmail user label", FolderInfo{Name: "Work"}, RoleNone},
		{"the bare gmail namespace", FolderInfo{Name: "[Gmail]", Attributes: []string{`\Noselect`}}, RoleNone},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.want, RoleOf(test.folder))
		})
	}
}

func TestIsGmailLayout(t *testing.T) {
	t.Parallel()
	assert.True(t, IsGmailLayout([]FolderInfo{{Name: "INBOX"}, {Name: "[Gmail]/Sent Mail"}}))
	assert.True(t, IsGmailLayout([]FolderInfo{{Name: "[Google Mail]/Drafts"}}))
	assert.True(t, IsGmailLayout([]FolderInfo{{Name: "Alles", Attributes: []string{`\All`}}}))
	assert.False(t, IsGmailLayout([]FolderInfo{{Name: "INBOX"}, {Name: "Sent Items"}}))
	assert.False(t, IsGmailLayout(nil))
}

func TestPlanFoldersOrdersAndMaps(t *testing.T) {
	t.Parallel()
	source := []FolderInfo{
		{Name: "[Gmail]/All Mail", Delimiter: '/', Attributes: []string{`\All`}},
		{Name: "Work", Delimiter: '/'},
		{Name: "[Gmail]", Delimiter: '/', Attributes: []string{`\Noselect`}},
		{Name: "[Gmail]/Starred", Delimiter: '/', Attributes: []string{`\Flagged`}},
		{Name: "[Gmail]/Important", Delimiter: '/', Attributes: []string{`\Important`}},
		{Name: "[Gmail]/Spam", Delimiter: '/', Attributes: []string{`\Junk`}},
		{Name: "[Gmail]/Sent Mail", Delimiter: '/', Attributes: []string{`\Sent`}},
		{Name: "INBOX", Delimiter: '/'},
	}
	plans := PlanFolders(source, nil, true)

	order := make([]string, 0, len(plans))
	skipped := map[string]string{}
	for _, plan := range plans {
		order = append(order, plan.Source.Name)
		if plan.Skipped() {
			skipped[plan.Source.Name] = plan.SkipReason
		}
	}
	assert.Equal(t, "INBOX", order[0])
	assert.Equal(t, "[Gmail]/Sent Mail", order[1])
	assert.Equal(t, "[Gmail]/Spam", order[2])
	assert.Equal(t, "[Gmail]/All Mail", order[len(order)-1], "All Mail is imported last")
	assert.Contains(t, skipped, "[Gmail]")
	assert.Contains(t, skipped, "[Gmail]/Starred")
	assert.Contains(t, skipped, "[Gmail]/Important")
	assert.NotContains(t, skipped, "Work")

	destNames := map[string]string{}
	for _, plan := range plans {
		destNames[plan.Source.Name] = plan.DestName
	}
	assert.Equal(t, "INBOX", destNames["INBOX"])
	assert.Equal(t, "Sent", destNames["[Gmail]/Sent Mail"])
	assert.Equal(t, "Junk", destNames["[Gmail]/Spam"])
	assert.Equal(t, "Archive", destNames["[Gmail]/All Mail"])
	assert.Equal(t, "Work", destNames["Work"])
	assert.True(t, plans[len(plans)-1].IsGmailAllMail)
}

func TestPlanFoldersUsesExistingDestinationFolders(t *testing.T) {
	t.Parallel()
	destination := []FolderInfo{
		{Name: "INBOX", Delimiter: '.'},
		{Name: "Sent Items", Delimiter: '.', Attributes: []string{`\Sent`}},
		{Name: "Deleted Items", Delimiter: '.'},
	}
	source := []FolderInfo{
		{Name: "Sent Messages", Delimiter: '/', Attributes: []string{`\Sent`}},
		{Name: "Trash", Delimiter: '/', Attributes: []string{`\Trash`}},
		{Name: "Clients/Acme", Delimiter: '/'},
	}
	destNames := map[string]string{}
	for _, plan := range PlanFolders(source, destination, false) {
		destNames[plan.Source.Name] = plan.DestName
	}
	assert.Equal(t, "Sent Items", destNames["Sent Messages"], "the destination's own sent folder is reused")
	assert.Equal(t, "Deleted Items", destNames["Trash"], "found by name when it has no special-use attribute")
	assert.Equal(t, "Clients.Acme", destNames["Clients/Acme"], "the hierarchy delimiter follows the destination")
}

func TestPlanFoldersWithoutGmailKeepsVirtualFolders(t *testing.T) {
	t.Parallel()
	plans := PlanFolders([]FolderInfo{{Name: "Starred", Attributes: []string{`\Flagged`}}}, nil, false)
	assert.False(t, plans[0].Skipped())
	assert.False(t, plans[0].IsGmailAllMail)
}

func TestPlanFoldersSkipsUnselectable(t *testing.T) {
	t.Parallel()
	plans := PlanFolders([]FolderInfo{
		{Name: "Shared", Attributes: []string{`\Noselect`}},
		{Name: "Gone", Attributes: []string{`\NonExistent`}},
	}, nil, false)
	assert.True(t, plans[0].Skipped())
	assert.True(t, plans[1].Skipped())
}

func TestPlanFoldersNamesAnEmptyFolder(t *testing.T) {
	t.Parallel()
	plans := PlanFolders([]FolderInfo{{Name: "//", Delimiter: '/'}}, nil, false)
	assert.Equal(t, unnamedFolderName, plans[0].DestName)
}

func FuzzPlanFolders(f *testing.F) {
	f.Add("INBOX", "/", `\Sent`)
	f.Add("[Gmail]/Sent Mail", "/", "")
	f.Add("INBOX.Drafts", ".", `\Noselect`)
	f.Add("", "", "")
	f.Fuzz(func(t *testing.T, name, delimiter, attribute string) {
		folder := FolderInfo{Name: name, Attributes: []string{attribute}}
		if runes := []rune(delimiter); len(runes) > 0 {
			folder.Delimiter = runes[0]
		}
		role := RoleOf(folder)
		for _, gmail := range []bool{false, true} {
			plans := PlanFolders([]FolderInfo{folder}, nil, gmail)
			if len(plans) != 1 {
				t.Fatalf("got %d plans for one folder", len(plans))
			}
			if plans[0].Role != role {
				t.Fatalf("role differs between RoleOf (%q) and PlanFolders (%q)", role, plans[0].Role)
			}
			if !plans[0].Skipped() && strings.TrimSpace(plans[0].DestName) == "" {
				t.Fatalf("empty destination name for %q", name)
			}
		}
	})
}
