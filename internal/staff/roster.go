package staff

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// maxRosterBytes bounds the roster file.
const maxRosterBytes = 1 << 20

var staffIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Member is one staff member of the roster.
type Member struct {
	// ID is the stable identifier written to audit trails (not an email
	// address), for example "stf_ada".
	ID string `json:"id"`
	// Subject is the identity the Zero Trust proxy asserts after SSO and
	// passkey MFA, compared case-insensitively.
	Subject string `json:"subject"`
	// Role is the staff role.
	Role Role `json:"role"`
}

// Actor returns the member as the actor of a call.
func (m Member) Actor() Actor { return Actor{ID: m.ID, Role: m.Role} }

// Roster maps Zero Trust subjects to staff members. It is built from the
// roster file that deploy/gitops mounts (the platform_staff table of ADR-026
// does not exist in the Mail Core yet), and is immutable.
type Roster struct {
	bySubject map[string]Member
}

// ErrRoster reports an invalid roster.
var ErrRoster = errors.New("staff: invalid roster")

// ParseRoster parses {"staff":[{"id","subject","role"}]}. It rejects unknown
// fields, an invalid ID or role, a duplicate ID or subject, and an empty
// roster (no one could ever sign in).
func ParseRoster(data []byte) (*Roster, error) {
	if len(data) > maxRosterBytes {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrRoster, maxRosterBytes)
	}
	var doc struct {
		Staff []Member `json:"staff"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRoster, err)
	}
	if len(doc.Staff) == 0 {
		return nil, fmt.Errorf("%w: no staff members", ErrRoster)
	}
	roster := &Roster{bySubject: make(map[string]Member, len(doc.Staff))}
	seenIDs := make(map[string]bool, len(doc.Staff))
	for i, member := range doc.Staff {
		member.Subject = strings.ToLower(strings.TrimSpace(member.Subject))
		switch {
		case !staffIDPattern.MatchString(member.ID):
			return nil, fmt.Errorf("%w: entry %d: id must match %s", ErrRoster, i, staffIDPattern)
		case member.Subject == "" || len(member.Subject) > 254:
			return nil, fmt.Errorf("%w: entry %d: subject must be 1 to 254 characters", ErrRoster, i)
		case !member.Role.Valid():
			return nil, fmt.Errorf("%w: entry %d: unknown role", ErrRoster, i)
		case seenIDs[member.ID]:
			return nil, fmt.Errorf("%w: entry %d: duplicate id", ErrRoster, i)
		}
		if _, dup := roster.bySubject[member.Subject]; dup {
			return nil, fmt.Errorf("%w: entry %d: duplicate subject", ErrRoster, i)
		}
		seenIDs[member.ID] = true
		roster.bySubject[member.Subject] = member
	}
	return roster, nil
}

// LoadRoster reads and parses the roster file at path.
func LoadRoster(path string) (*Roster, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the path is operator configuration (CONCORD_ADMIN_ROSTER_FILE)
	if err != nil {
		return nil, fmt.Errorf("%w: reading file: %w", ErrRoster, err)
	}
	return ParseRoster(data)
}

// Lookup returns the member the subject names.
func (r *Roster) Lookup(subject string) (Member, bool) {
	if r == nil {
		return Member{}, false
	}
	member, ok := r.bySubject[strings.ToLower(strings.TrimSpace(subject))]
	return member, ok
}

// ByID returns the member with the roster ID.
func (r *Roster) ByID(id string) (Member, bool) {
	if r == nil {
		return Member{}, false
	}
	for _, member := range r.bySubject {
		if member.ID == id {
			return member, true
		}
	}
	return Member{}, false
}
