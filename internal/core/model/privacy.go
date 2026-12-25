package model

import "time"

// ExportSubject is whose data an export holds.
type ExportSubject string

// Export subjects.
const (
	ExportOrganization ExportSubject = "organization"
	ExportUser         ExportSubject = "user"
)

// Valid reports whether s is a known subject.
func (s ExportSubject) Valid() bool { return s == ExportOrganization || s == ExportUser }

// ExportStatus is the state of an export job.
type ExportStatus string

// Export statuses.
const (
	// ExportPending is queued or being built.
	ExportPending ExportStatus = "pending"
	// ExportCompleted has an archive that can be downloaded.
	ExportCompleted ExportStatus = "completed"
	// ExportFailed produced nothing.
	ExportFailed ExportStatus = "failed"
	// ExportExpired had an archive that has since been deleted.
	ExportExpired ExportStatus = "expired"
)

// Export failure codes.
const (
	ExportFailureTooLarge = "too_large"
	ExportFailureInternal = "internal"
)

const (
	// ExportLifetime is how long a completed archive can be downloaded
	// before it is deleted (docs/COMPLIANCE.md section 2).
	ExportLifetime = 24 * time.Hour
	// MaxExportBytes bounds one archive.
	MaxExportBytes = 32 << 20
)

// PrivacyExport is one asynchronous export of an organization's or a console
// user's data.
type PrivacyExport struct {
	ID      PrivacyExportID
	OrgID   OrgID
	Subject ExportSubject
	// SubjectUserID is the user of a user export, empty otherwise.
	SubjectUserID UserID
	// RequestedBy is the actor ID of the caller who asked.
	RequestedBy string
	Status      ExportStatus
	// BlobKey names the archive while it exists.
	BlobKey   string
	SizeBytes int64
	// Attempts counts claims; it fences the runner's write.
	Attempts int
	// LeaseUntil is when an unfinished claim may be taken over.
	LeaseUntil  time.Time
	FailureCode string
	CreatedAt   time.Time
	CompletedAt time.Time
	ExpiresAt   time.Time
}

// Expired reports whether a completed export's download window has passed.
func (e PrivacyExport) Expired(now time.Time) bool {
	return !e.ExpiresAt.IsZero() && !now.Before(e.ExpiresAt)
}

// ExportVisibility selects the exports a caller may see.
type ExportVisibility struct {
	// Organization includes the organization's exports.
	Organization bool
	// UserID includes this user's own exports.
	UserID UserID
}

// Sees reports whether e is visible.
func (v ExportVisibility) Sees(e PrivacyExport) bool {
	if e.Subject == ExportOrganization {
		return v.Organization
	}
	return v.UserID != "" && e.SubjectUserID == v.UserID
}
