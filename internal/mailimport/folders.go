package mailimport

import (
	"slices"
	"sort"
	"strings"
)

// Role is the purpose of a well-known folder.
type Role string

// Folder roles, in the order they are imported.
const (
	RoleNone    Role = ""
	RoleInbox   Role = "inbox"
	RoleSent    Role = "sent"
	RoleDrafts  Role = "drafts"
	RoleTrash   Role = "trash"
	RoleJunk    Role = "junk"
	RoleArchive Role = "archive"
)

// canonicalFolderNames are the destination names used when the Concord
// mailbox has no folder with the role yet.
var canonicalFolderNames = map[Role]string{
	RoleInbox:   "INBOX",
	RoleSent:    "Sent",
	RoleDrafts:  "Drafts",
	RoleTrash:   "Trash",
	RoleJunk:    "Junk",
	RoleArchive: "Archive",
}

// unnamedFolderName stands in for a folder whose name is empty once its
// delimiters are trimmed.
const unnamedFolderName = "Imported"

// specialUseRoles maps RFC 6154 attributes to roles. \All (Gmail's "All
// Mail") is an archive: it holds every message that is not in Spam or Trash.
var specialUseRoles = map[string]Role{
	`\sent`:    RoleSent,
	`\drafts`:  RoleDrafts,
	`\trash`:   RoleTrash,
	`\junk`:    RoleJunk,
	`\archive`: RoleArchive,
	`\all`:     RoleArchive,
}

// folderNameRoles is the fallback when a server sends no SPECIAL-USE
// (Microsoft 365, many older servers, Gmail in some locales), keyed by the
// lower-cased name without namespace prefix.
var folderNameRoles = map[string]Role{
	"inbox":         RoleInbox,
	"sent":          RoleSent,
	"sent mail":     RoleSent,
	"sent items":    RoleSent,
	"sent messages": RoleSent,
	"drafts":        RoleDrafts,
	"draft":         RoleDrafts,
	"trash":         RoleTrash,
	"bin":           RoleTrash,
	"deleted items": RoleTrash,
	"deleted":       RoleTrash,
	"junk":          RoleJunk,
	"junk email":    RoleJunk,
	"junk e-mail":   RoleJunk,
	"junk mail":     RoleJunk,
	"spam":          RoleJunk,
	"bulk mail":     RoleJunk,
	"archive":       RoleArchive,
	"archives":      RoleArchive,
	"all mail":      RoleArchive,
}

// gmailNamespaces are the prefixes of Gmail's system folders.
var gmailNamespaces = []string{"[gmail]", "[google mail]"}

// RoleOf returns the role of a folder: its SPECIAL-USE attribute first, then
// its name.
func RoleOf(folder FolderInfo) Role {
	for _, attribute := range folder.Attributes {
		if role, found := specialUseRoles[strings.ToLower(attribute)]; found {
			return role
		}
	}
	return folderNameRoles[roleLookupKey(folder)]
}

// roleLookupKey lower-cases the name and drops a Gmail namespace or an
// INBOX. namespace prefix ("INBOX.Sent" on Courier and Cyrus).
func roleLookupKey(folder FolderInfo) string {
	key := strings.ToLower(strings.TrimSpace(folder.Name))
	for _, namespace := range gmailNamespaces {
		if rest, found := strings.CutPrefix(key, namespace); found && rest != "" {
			return strings.TrimLeft(rest, "/.")
		}
	}
	if folder.Delimiter != 0 {
		if rest, found := strings.CutPrefix(key, "inbox"+string(folder.Delimiter)); found && rest != "" {
			return rest
		}
	}
	return key
}

// IsGmailLayout reports whether folders look like a Gmail account: system
// folders under "[Gmail]" or "[Google Mail]", or an \All folder. Gmail shows a
// message in every label folder it carries.
func IsGmailLayout(folders []FolderInfo) bool {
	for _, folder := range folders {
		lowered := strings.ToLower(folder.Name)
		for _, namespace := range gmailNamespaces {
			if strings.HasPrefix(lowered, namespace) {
				return true
			}
		}
		if hasAttribute(folder, `\All`) {
			return true
		}
	}
	return false
}

func hasAttribute(folder FolderInfo, attribute string) bool {
	return slices.ContainsFunc(folder.Attributes, func(have string) bool {
		return strings.EqualFold(have, attribute)
	})
}

// FolderPlan says where one source folder goes.
type FolderPlan struct {
	Source FolderInfo
	Role   Role
	// DestName is the Concord folder the messages are appended to.
	DestName string
	// SkipReason is set when the folder is not imported.
	SkipReason string
	// IsGmailAllMail is true for Gmail's All Mail: it only receives the
	// messages that no label folder imported.
	IsGmailAllMail bool
}

// Skipped reports whether the folder is left out.
func (plan FolderPlan) Skipped() bool { return plan.SkipReason != "" }

// PlanFolders maps source folders onto the destination, ordered so that the
// well-known folders come first and Gmail's All Mail last. destination lists
// the Concord folders that exist (nil in a dry run: canonical names are
// used).
func PlanFolders(source, destination []FolderInfo, gmail bool) []FolderPlan {
	destRoles := destinationRoleNames(destination)
	destDelimiter := destinationDelimiter(destination)
	plans := make([]FolderPlan, 0, len(source))
	for _, folder := range source {
		plan := FolderPlan{Source: folder, Role: RoleOf(folder)}
		plan.IsGmailAllMail = gmail && hasAttribute(folder, `\All`)
		switch {
		case hasAttribute(folder, `\Noselect`) || hasAttribute(folder, `\NonExistent`):
			plan.SkipReason = "not selectable"
		case gmail && (hasAttribute(folder, `\Flagged`) || hasAttribute(folder, `\Important`)):
			plan.SkipReason = "Gmail virtual folder; its messages are imported from their labels"
		default:
			plan.DestName = destinationName(plan, destRoles, destDelimiter)
		}
		plans = append(plans, plan)
	}
	sort.SliceStable(plans, func(first, second int) bool {
		if rank(plans[first].Role) != rank(plans[second].Role) {
			return rank(plans[first].Role) < rank(plans[second].Role)
		}
		return plans[first].Source.Name < plans[second].Source.Name
	})
	return plans
}

// rank orders roles for import: inbox first, archive last, so that Gmail's
// label folders claim their messages before All Mail does.
func rank(role Role) int {
	order := []Role{RoleInbox, RoleSent, RoleDrafts, RoleTrash, RoleJunk, RoleNone, RoleArchive}
	return slices.Index(order, role)
}

// destinationRoleNames finds the Concord folder that already has each role.
func destinationRoleNames(destination []FolderInfo) map[Role]string {
	names := make(map[Role]string)
	for _, folder := range destination {
		role := RoleOf(folder)
		if _, taken := names[role]; role != RoleNone && !taken {
			names[role] = folder.Name
		}
	}
	return names
}

func destinationDelimiter(destination []FolderInfo) rune {
	for _, folder := range destination {
		if folder.Delimiter != 0 {
			return folder.Delimiter
		}
	}
	return '/'
}

func destinationName(plan FolderPlan, destRoles map[Role]string, destDelimiter rune) string {
	if plan.Role != RoleNone {
		if name, found := destRoles[plan.Role]; found {
			return name
		}
		return canonicalFolderNames[plan.Role]
	}
	name := plan.Source.Name
	if plan.Source.Delimiter != 0 && plan.Source.Delimiter != destDelimiter {
		name = strings.ReplaceAll(name, string(plan.Source.Delimiter), string(destDelimiter))
	}
	name = strings.TrimSpace(strings.Trim(strings.TrimSpace(name), string(destDelimiter)))
	if name == "" {
		return unnamedFolderName
	}
	return name
}
