package model

import "time"

// Mailbox retention and data requests (docs/COMPLIANCE.md §3, docs/INBOX.md
// §9).
const (
	// MaxRetentionDays is the longest mailbox retention (ten years).
	MaxRetentionDays = 3650
	// ExportLinkTTL is how long the download link of a finished mailbox
	// export works; the export file is deleted after it.
	ExportLinkTTL = 24 * time.Hour
	// ExportLinkSlack is how far past ExportLinkTTL a reported expiry may
	// lie (clock skew, the time to write the file): a link that lives longer
	// is refused, so a faulty adapter cannot make a download link permanent.
	ExportLinkSlack = time.Hour
	// MaxDataRequestWork bounds the requests concord-inbox is handed for
	// one domain at a time.
	MaxDataRequestWork = 50
)

// CheckRetentionDays validates a mailbox retention: 0 keeps mail until the
// user deletes it, otherwise 1 to MaxRetentionDays days.
func CheckRetentionDays(days int) error {
	if days < 0 || days > MaxRetentionDays {
		return Invalid("retention_days", "must be 0 (keep) or between 1 and 3650 days")
	}
	return nil
}

// MailboxDataRequestKind is what a request does to the mail of a mailbox.
type MailboxDataRequestKind string

// Request kinds.
const (
	// DataRequestErase deletes every message of the mailbox from the mail
	// server and the search index (GDPR erasure of the mailbox content).
	// The mailbox, its address and its settings stay.
	DataRequestErase MailboxDataRequestKind = "erase"
	// DataRequestExport writes every message of the mailbox into an mbox
	// file that can be downloaded for ExportLinkTTL (GDPR export).
	DataRequestExport MailboxDataRequestKind = "export"
)

// Valid reports whether k is a known kind.
func (k MailboxDataRequestKind) Valid() bool {
	return k == DataRequestErase || k == DataRequestExport
}

// MailboxDataRequestStatus is how far a request has been carried out.
type MailboxDataRequestStatus string

// Request statuses.
const (
	// DataRequestPending: waiting for concord-inbox.
	DataRequestPending MailboxDataRequestStatus = "pending"
	// DataRequestCompleted: carried out (an export is downloadable until
	// its ExpiresAt).
	DataRequestCompleted MailboxDataRequestStatus = "completed"
	// DataRequestFailed: concord-inbox gave up; the FailureCode says why.
	DataRequestFailed MailboxDataRequestStatus = "failed"
	// DataRequestExpired: an export whose file was deleted.
	DataRequestExpired MailboxDataRequestStatus = "expired"
)

// Valid reports whether s is a known status.
func (s MailboxDataRequestStatus) Valid() bool {
	switch s {
	case DataRequestPending, DataRequestCompleted, DataRequestFailed, DataRequestExpired:
		return true
	}
	return false
}

// Failure codes of a failed request: a closed set, never server text.
const (
	// DataRequestMailboxMissing: the mail server has no account for the mailbox.
	DataRequestMailboxMissing = "mailbox_missing"
	// DataRequestExportFailed: the export file could not be produced or stored.
	DataRequestExportFailed = "export_failed"
)

// ValidDataRequestFailureCode reports whether code is a known failure code.
func ValidDataRequestFailureCode(code string) bool {
	return code == DataRequestMailboxMissing || code == DataRequestExportFailed
}

// MailboxDataRequest is a request to erase or export the mail of a mailbox.
type MailboxDataRequest struct {
	// ID is the request ID.
	ID MailboxDataRequestID
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID and MailboxID name the mailbox.
	DomainID  DomainID
	MailboxID MailboxID
	// Kind is what the request does.
	Kind MailboxDataRequestKind
	// Status is how far it has been carried out.
	Status MailboxDataRequestStatus
	// RequestedBy is the actor that asked (an audit actor ID, not PII).
	RequestedBy string
	// RequestedAt is when it was made.
	RequestedAt time.Time
	// CompletedAt is when concord-inbox finished it; zero while pending.
	CompletedAt time.Time
	// MessageCount is the number of messages erased or exported.
	MessageCount int64
	// SizeBytes is the size of the export file.
	SizeBytes int64
	// DownloadURL is the signed link of a completed export until
	// ExpiresAt; empty otherwise. It is a bearer credential: it is only
	// returned to the tenant that asked and never logged.
	DownloadURL string
	// ExpiresAt is when the download link stops working and the file is
	// deleted; zero for an erase and until an export completes.
	ExpiresAt time.Time
	// FailureCode is one of the DataRequest failure codes while Status is
	// DataRequestFailed.
	FailureCode string
}

// MailboxDataResult is what concord-inbox reports for a request.
type MailboxDataResult struct {
	// Status is DataRequestCompleted, DataRequestFailed or, for a
	// completed export past its expiry, DataRequestExpired.
	Status MailboxDataRequestStatus
	// MessageCount and SizeBytes describe a completed request.
	MessageCount, SizeBytes int64
	// DownloadURL and ExpiresAt describe a completed export.
	DownloadURL string
	ExpiresAt   time.Time
	// FailureCode is set exactly for DataRequestFailed.
	FailureCode string
}

// CheckMailboxDataResult validates a result reported for a request of the
// given kind.
func CheckMailboxDataResult(kind MailboxDataRequestKind, result MailboxDataResult) error {
	switch {
	case result.MessageCount < 0 || result.SizeBytes < 0:
		return Invalid("message_count", "must not be negative")
	case result.Status != DataRequestCompleted && result.Status != DataRequestFailed && result.Status != DataRequestExpired:
		return Invalid("status", "must be completed, failed or expired")
	case result.Status == DataRequestFailed && !ValidDataRequestFailureCode(result.FailureCode):
		return Invalid("failure_code", "must be mailbox_missing or export_failed")
	case result.Status != DataRequestFailed && result.FailureCode != "":
		return Invalid("failure_code", "must be empty unless the request failed")
	case result.Status == DataRequestExpired && kind != DataRequestExport:
		return Invalid("status", "only an export expires")
	case result.Status == DataRequestCompleted:
		return checkCompletedDataResult(kind, result)
	}
	return nil
}

// checkCompletedDataResult checks the download an outcome carries: an export
// has a link and an expiry, an erase has neither.
func checkCompletedDataResult(kind MailboxDataRequestKind, result MailboxDataResult) error {
	hasDownload := result.DownloadURL != "" || !result.ExpiresAt.IsZero() || result.SizeBytes != 0
	switch {
	case kind == DataRequestExport && (result.DownloadURL == "" || result.ExpiresAt.IsZero()):
		return Invalid("download_url", "a completed export needs a download URL and an expiry")
	case kind == DataRequestErase && hasDownload:
		return Invalid("download_url", "an erase has no download")
	}
	return nil
}

// CheckExportExpiry refuses a completed export whose link outlives
// ExportLinkTTL (plus ExportLinkSlack) from now. Other results pass.
func CheckExportExpiry(result MailboxDataResult, now time.Time) error {
	if result.Status == DataRequestCompleted && !result.ExpiresAt.IsZero() && result.ExpiresAt.After(now.Add(ExportLinkTTL+ExportLinkSlack)) {
		return Invalid("expire_time", "the download link must not outlive the export link lifetime")
	}
	return nil
}

// CheckMailboxDataRequest validates a request about to be stored for orgID.
func CheckMailboxDataRequest(orgID OrgID, r *MailboxDataRequest) error {
	switch {
	case orgID == "" || r.OrgID != orgID || r.ID == "" || r.DomainID == "" || r.MailboxID == "":
		return Invalid("request", "id, domain_id and mailbox_id are required and org_id must match the tenant")
	case !r.Kind.Valid():
		return Invalid("kind", "must be erase or export")
	case r.Status != DataRequestPending:
		return Invalid("status", "a new request is pending")
	case r.RequestedBy == "" || r.RequestedAt.IsZero():
		return Invalid("requested_by", "requested_by and requested_at are required")
	}
	return nil
}
