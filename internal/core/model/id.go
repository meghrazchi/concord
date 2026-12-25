package model

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// UUID is a 16-byte RFC 9562 UUID. Concord generates version 7 (time-ordered)
// UUIDs; the PostgreSQL driver stores them in UUID columns.
type UUID [16]byte

// NilUUID is the all-zero UUID.
var NilUUID UUID

// NewUUIDv7 builds a version 7 UUID from t (millisecond precision) and 74 bits
// read from r, which should be crypto/rand.Reader in production.
func NewUUIDv7(t time.Time, r io.Reader) (UUID, error) {
	var u UUID
	if _, err := io.ReadFull(r, u[6:]); err != nil {
		return NilUUID, fmt.Errorf("uuidv7: reading randomness: %w", err)
	}
	ms := uint64(t.UnixMilli())
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], ms)
	copy(u[:6], ts[2:])
	u[6] = (u[6] & 0x0f) | 0x70 // version 7
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 9562 variant
	return u, nil
}

// String returns the canonical 8-4-4-4-12 lower-case form.
func (u UUID) String() string {
	var b [36]byte
	hex.Encode(b[0:8], u[0:4])
	b[8] = '-'
	hex.Encode(b[9:13], u[4:6])
	b[13] = '-'
	hex.Encode(b[14:18], u[6:8])
	b[18] = '-'
	hex.Encode(b[19:23], u[8:10])
	b[23] = '-'
	hex.Encode(b[24:], u[10:])
	return string(b[:])
}

// ParseUUID parses the canonical 8-4-4-4-12 form (either case).
func ParseUUID(s string) (UUID, error) {
	var u UUID
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return NilUUID, Invalid("uuid", "must be 8-4-4-4-12 hex")
	}
	h := s[0:8] + s[9:13] + s[14:18] + s[19:23] + s[24:]
	if _, err := hex.Decode(u[:], []byte(h)); err != nil {
		return NilUUID, Invalid("uuid", "must be 8-4-4-4-12 hex")
	}
	return u, nil
}

// Time returns the millisecond timestamp embedded in a version 7 UUID.
func (u UUID) Time() time.Time {
	var ts [8]byte
	copy(ts[2:], u[:6])
	return time.UnixMilli(int64(binary.BigEndian.Uint64(ts[:]))).UTC() //nolint:gosec // G115: 48-bit value always fits
}

// Crockford base32 (ULID alphabet): IDs sort lexically in creation order.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// encodedLen is the length of a 128-bit value in Crockford base32.
const encodedLen = 26

var crockfordIndex = func() (t [256]byte) {
	for i := range t {
		t[i] = 0xff
	}
	for i := range len(crockford) {
		t[crockford[i]] = byte(i)
	}
	return t
}()

func encode(u UUID) string {
	hi := binary.BigEndian.Uint64(u[:8])
	lo := binary.BigEndian.Uint64(u[8:])
	var out [encodedLen]byte
	for i := encodedLen - 1; i >= 0; i-- {
		out[i] = crockford[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out[:])
}

var errBadEncoding = errors.New("bad id encoding")

func decode(s string) (UUID, error) {
	if len(s) != encodedLen || crockfordIndex[s[0]] > 7 { // 26*5 = 130 bits: top 2 must be 0
		return NilUUID, errBadEncoding
	}
	var high, low uint64
	for i := range encodedLen {
		v := crockfordIndex[s[i]]
		if v == 0xff {
			return NilUUID, errBadEncoding
		}
		high = high<<5 | low>>59
		low = low<<5 | uint64(v)
	}
	var u UUID
	binary.BigEndian.PutUint64(u[:8], high)
	binary.BigEndian.PutUint64(u[8:], low)
	return u, nil
}

// ID prefixes (docs/API.md §2). Each is followed by "_" and 26 upper-case
// Crockford base32 characters encoding a UUID.
const (
	PrefixOrg         = "org"
	PrefixCredential  = "key"
	PrefixDomain      = "dom"
	PrefixMessage     = "msg"
	PrefixSuppression = "sup"
	PrefixEvent       = "evt"
	PrefixAudit       = "aud"
	PrefixWebhook     = "whk"
	PrefixDelivery    = "whd"
	PrefixUser        = "usr"
	PrefixSession     = "ses"
	PrefixInvitation  = "inv"
	PrefixPasskey     = "pky"
	PrefixDNSConn     = "dnc"
	PrefixOAuthClient = "ocl"
	PrefixOAuthGrant  = "ogr"
	PrefixMailbox     = "mbx"
	PrefixAlias       = "als"
	PrefixRoute       = "rte"
	PrefixAppPassword = "apw"
	PrefixDataRequest = "mdr"
	PrefixExport      = "pex"
	PrefixContact     = "ctc"
	PrefixAudience    = "aun"
	PrefixImportJob   = "cij"
	PrefixCampaign    = "cmp"
	PrefixDispute     = "dsp"
)

func formatID(prefix string, u UUID) string { return prefix + "_" + encode(u) }

func parseID(prefix, field, s string) (UUID, error) {
	rest, ok := strings.CutPrefix(s, prefix+"_")
	if !ok {
		return NilUUID, Invalid(field, "must start with "+prefix+"_")
	}
	u, err := decode(rest)
	if err != nil {
		return NilUUID, Invalid(field, "malformed identifier")
	}
	return u, nil
}

func parseTyped[T ~string](prefix, field, s string) (T, error) {
	if _, err := parseID(prefix, field, s); err != nil {
		return "", err
	}
	return T(s), nil
}

// OrgID identifies an organization (tenant), for example
// "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V".
type OrgID string

// NewOrgID formats u as an OrgID.
func NewOrgID(u UUID) OrgID { return OrgID(formatID(PrefixOrg, u)) }

// ParseOrgID validates s and returns it as an OrgID.
func ParseOrgID(s string) (OrgID, error) {
	return parseTyped[OrgID](PrefixOrg, "org_id", s)
}

// UUID returns the underlying UUID.
func (id OrgID) UUID() (UUID, error) { return parseID(PrefixOrg, "org_id", string(id)) }

// CredentialID identifies a credential ("key_...").
type CredentialID string

// NewCredentialID formats u as a CredentialID.
func NewCredentialID(u UUID) CredentialID { return CredentialID(formatID(PrefixCredential, u)) }

// ParseCredentialID validates s and returns it as a CredentialID.
func ParseCredentialID(s string) (CredentialID, error) {
	return parseTyped[CredentialID](PrefixCredential, "credential_id", s)
}

// UUID returns the underlying UUID.
func (id CredentialID) UUID() (UUID, error) {
	return parseID(PrefixCredential, "credential_id", string(id))
}

// DomainID identifies a sending domain ("dom_...").
type DomainID string

// NewDomainID formats u as a DomainID.
func NewDomainID(u UUID) DomainID { return DomainID(formatID(PrefixDomain, u)) }

// ParseDomainID validates s and returns it as a DomainID.
func ParseDomainID(s string) (DomainID, error) {
	return parseTyped[DomainID](PrefixDomain, "domain_id", s)
}

// UUID returns the underlying UUID.
func (id DomainID) UUID() (UUID, error) { return parseID(PrefixDomain, "domain_id", string(id)) }

// MessageID identifies an accepted message ("msg_...").
type MessageID string

// NewMessageID formats u as a MessageID.
func NewMessageID(u UUID) MessageID { return MessageID(formatID(PrefixMessage, u)) }

// ParseMessageID validates s and returns it as a MessageID.
func ParseMessageID(s string) (MessageID, error) {
	return parseTyped[MessageID](PrefixMessage, "message_id", s)
}

// UUID returns the underlying UUID.
func (id MessageID) UUID() (UUID, error) { return parseID(PrefixMessage, "message_id", string(id)) }

// SuppressionID identifies a suppression-list entry ("sup_...").
type SuppressionID string

// NewSuppressionID formats u as a SuppressionID.
func NewSuppressionID(u UUID) SuppressionID { return SuppressionID(formatID(PrefixSuppression, u)) }

// ParseSuppressionID validates s and returns it as a SuppressionID.
func ParseSuppressionID(s string) (SuppressionID, error) {
	return parseTyped[SuppressionID](PrefixSuppression, "suppression_id", s)
}

// UUID returns the underlying UUID.
func (id SuppressionID) UUID() (UUID, error) {
	return parseID(PrefixSuppression, "suppression_id", string(id))
}

// EventID identifies a message event ("evt_...").
type EventID string

// NewEventID formats u as an EventID.
func NewEventID(u UUID) EventID { return EventID(formatID(PrefixEvent, u)) }

// ParseEventID validates s and returns it as an EventID.
func ParseEventID(s string) (EventID, error) {
	return parseTyped[EventID](PrefixEvent, "event_id", s)
}

// UUID returns the underlying UUID.
func (id EventID) UUID() (UUID, error) { return parseID(PrefixEvent, "event_id", string(id)) }

// AuditEventID identifies an audit-log entry ("aud_...").
type AuditEventID string

// NewAuditEventID formats u as an AuditEventID.
func NewAuditEventID(u UUID) AuditEventID { return AuditEventID(formatID(PrefixAudit, u)) }

// ParseAuditEventID validates s and returns it as an AuditEventID.
func ParseAuditEventID(s string) (AuditEventID, error) {
	return parseTyped[AuditEventID](PrefixAudit, "event_id", s)
}

// UUID returns the underlying UUID.
func (id AuditEventID) UUID() (UUID, error) { return parseID(PrefixAudit, "event_id", string(id)) }

// WebhookEndpointID identifies a customer webhook endpoint ("whk_...").
type WebhookEndpointID string

// NewWebhookEndpointID formats u as a WebhookEndpointID.
func NewWebhookEndpointID(u UUID) WebhookEndpointID {
	return WebhookEndpointID(formatID(PrefixWebhook, u))
}

// ParseWebhookEndpointID validates s and returns it as a WebhookEndpointID.
func ParseWebhookEndpointID(s string) (WebhookEndpointID, error) {
	return parseTyped[WebhookEndpointID](PrefixWebhook, "endpoint_id", s)
}

// UUID returns the underlying UUID.
func (id WebhookEndpointID) UUID() (UUID, error) {
	return parseID(PrefixWebhook, "endpoint_id", string(id))
}

// WebhookDeliveryID identifies one webhook delivery ("whd_...").
type WebhookDeliveryID string

// NewWebhookDeliveryID formats u as a WebhookDeliveryID.
func NewWebhookDeliveryID(u UUID) WebhookDeliveryID {
	return WebhookDeliveryID(formatID(PrefixDelivery, u))
}

// ParseWebhookDeliveryID validates s and returns it as a WebhookDeliveryID.
func ParseWebhookDeliveryID(s string) (WebhookDeliveryID, error) {
	return parseTyped[WebhookDeliveryID](PrefixDelivery, "delivery_id", s)
}

// UUID returns the underlying UUID.
func (id WebhookDeliveryID) UUID() (UUID, error) {
	return parseID(PrefixDelivery, "delivery_id", string(id))
}

// UserID identifies a console user ("usr_..."). Users are platform rows:
// one user can be a member of several organizations.
type UserID string

// NewUserID formats u as a UserID.
func NewUserID(u UUID) UserID { return UserID(formatID(PrefixUser, u)) }

// ParseUserID validates s and returns it as a UserID.
func ParseUserID(s string) (UserID, error) {
	return parseTyped[UserID](PrefixUser, "user_id", s)
}

// UUID returns the underlying UUID.
func (id UserID) UUID() (UUID, error) { return parseID(PrefixUser, "user_id", string(id)) }

// SessionID identifies a console session ("ses_..."). It is not the
// session token: the ID is safe to show and to log, the token is a secret.
type SessionID string

// NewSessionID formats u as a SessionID.
func NewSessionID(u UUID) SessionID { return SessionID(formatID(PrefixSession, u)) }

// ParseSessionID validates s and returns it as a SessionID.
func ParseSessionID(s string) (SessionID, error) {
	return parseTyped[SessionID](PrefixSession, "session_id", s)
}

// UUID returns the underlying UUID.
func (id SessionID) UUID() (UUID, error) { return parseID(PrefixSession, "session_id", string(id)) }

// InvitationID identifies an organization invitation ("inv_...").
type InvitationID string

// NewInvitationID formats u as an InvitationID.
func NewInvitationID(u UUID) InvitationID { return InvitationID(formatID(PrefixInvitation, u)) }

// ParseInvitationID validates s and returns it as an InvitationID.
func ParseInvitationID(s string) (InvitationID, error) {
	return parseTyped[InvitationID](PrefixInvitation, "invitation_id", s)
}

// UUID returns the underlying UUID.
func (id InvitationID) UUID() (UUID, error) {
	return parseID(PrefixInvitation, "invitation_id", string(id))
}

// DNSConnectionID identifies a DNS provider connection ("dnc_...").
type DNSConnectionID string

// NewDNSConnectionID formats u as a DNSConnectionID.
func NewDNSConnectionID(u UUID) DNSConnectionID { return DNSConnectionID(formatID(PrefixDNSConn, u)) }

// ParseDNSConnectionID validates s and returns it as a DNSConnectionID.
func ParseDNSConnectionID(s string) (DNSConnectionID, error) {
	return parseTyped[DNSConnectionID](PrefixDNSConn, "connection_id", s)
}

// UUID returns the underlying UUID.
func (id DNSConnectionID) UUID() (UUID, error) {
	return parseID(PrefixDNSConn, "connection_id", string(id))
}

// OAuthClientID identifies a dynamically registered OAuth client ("ocl_...").
// It is the public client_id of RFC 7591; clients are platform rows.
type OAuthClientID string

// NewOAuthClientID formats u as an OAuthClientID.
func NewOAuthClientID(u UUID) OAuthClientID { return OAuthClientID(formatID(PrefixOAuthClient, u)) }

// ParseOAuthClientID validates s and returns it as an OAuthClientID.
func ParseOAuthClientID(s string) (OAuthClientID, error) {
	return parseTyped[OAuthClientID](PrefixOAuthClient, "client_id", s)
}

// UUID returns the underlying UUID.
func (id OAuthClientID) UUID() (UUID, error) {
	return parseID(PrefixOAuthClient, "client_id", string(id))
}

// OAuthGrantID identifies an OAuth grant ("ogr_..."): one consent of a user
// for a client in one organization, and the token family it issues.
type OAuthGrantID string

// NewOAuthGrantID formats u as an OAuthGrantID.
func NewOAuthGrantID(u UUID) OAuthGrantID { return OAuthGrantID(formatID(PrefixOAuthGrant, u)) }

// ParseOAuthGrantID validates s and returns it as an OAuthGrantID.
func ParseOAuthGrantID(s string) (OAuthGrantID, error) {
	return parseTyped[OAuthGrantID](PrefixOAuthGrant, "grant_id", s)
}

// UUID returns the underlying UUID.
func (id OAuthGrantID) UUID() (UUID, error) {
	return parseID(PrefixOAuthGrant, "grant_id", string(id))
}

// MailboxID identifies a mailbox ("mbx_...").
type MailboxID string

// NewMailboxID formats u as a MailboxID.
func NewMailboxID(u UUID) MailboxID { return MailboxID(formatID(PrefixMailbox, u)) }

// ParseMailboxID validates s and returns it as a MailboxID.
func ParseMailboxID(s string) (MailboxID, error) {
	return parseTyped[MailboxID](PrefixMailbox, "mailbox_id", s)
}

// UUID returns the underlying UUID.
func (id MailboxID) UUID() (UUID, error) { return parseID(PrefixMailbox, "mailbox_id", string(id)) }

// AliasID identifies an alias ("als_...").
type AliasID string

// NewAliasID formats u as an AliasID.
func NewAliasID(u UUID) AliasID { return AliasID(formatID(PrefixAlias, u)) }

// ParseAliasID validates s and returns it as an AliasID.
func ParseAliasID(s string) (AliasID, error) {
	return parseTyped[AliasID](PrefixAlias, "alias_id", s)
}

// UUID returns the underlying UUID.
func (id AliasID) UUID() (UUID, error) { return parseID(PrefixAlias, "alias_id", string(id)) }

// InboundRouteID identifies an inbound route ("rte_...").
type InboundRouteID string

// NewInboundRouteID formats u as an InboundRouteID.
func NewInboundRouteID(u UUID) InboundRouteID { return InboundRouteID(formatID(PrefixRoute, u)) }

// ParseInboundRouteID validates s and returns it as an InboundRouteID.
func ParseInboundRouteID(s string) (InboundRouteID, error) {
	return parseTyped[InboundRouteID](PrefixRoute, "route_id", s)
}

// UUID returns the underlying UUID.
func (id InboundRouteID) UUID() (UUID, error) { return parseID(PrefixRoute, "route_id", string(id)) }

// AppPasswordID identifies a mailbox app password ("apw_...").
type AppPasswordID string

// NewAppPasswordID formats u as an AppPasswordID.
func NewAppPasswordID(u UUID) AppPasswordID { return AppPasswordID(formatID(PrefixAppPassword, u)) }

// ParseAppPasswordID validates s and returns it as an AppPasswordID.
func ParseAppPasswordID(s string) (AppPasswordID, error) {
	return parseTyped[AppPasswordID](PrefixAppPassword, "app_password_id", s)
}

// UUID returns the underlying UUID.
func (id AppPasswordID) UUID() (UUID, error) {
	return parseID(PrefixAppPassword, "app_password_id", string(id))
}

// MailboxDataRequestID identifies a request to erase or export the mail of
// a mailbox ("mdr_...").
type MailboxDataRequestID string

// NewMailboxDataRequestID formats u as a MailboxDataRequestID.
func NewMailboxDataRequestID(u UUID) MailboxDataRequestID {
	return MailboxDataRequestID(formatID(PrefixDataRequest, u))
}

// ParseMailboxDataRequestID validates s and returns it as a MailboxDataRequestID.
func ParseMailboxDataRequestID(s string) (MailboxDataRequestID, error) {
	return parseTyped[MailboxDataRequestID](PrefixDataRequest, "request_id", s)
}

// UUID returns the underlying UUID.
func (id MailboxDataRequestID) UUID() (UUID, error) {
	return parseID(PrefixDataRequest, "request_id", string(id))
}

// PasskeyID identifies a registered passkey ("pky_..."). It is not the
// WebAuthn credential ID, which the authenticator chooses.
type PasskeyID string

// NewPasskeyID formats u as a PasskeyID.
func NewPasskeyID(u UUID) PasskeyID { return PasskeyID(formatID(PrefixPasskey, u)) }

// ParsePasskeyID validates s and returns it as a PasskeyID.
func ParsePasskeyID(s string) (PasskeyID, error) {
	return parseTyped[PasskeyID](PrefixPasskey, "passkey_id", s)
}

// UUID returns the underlying UUID.
func (id PasskeyID) UUID() (UUID, error) { return parseID(PrefixPasskey, "passkey_id", string(id)) }

// ContactID identifies a marketing contact ("ctc_...").
type ContactID string

// NewContactID formats u as a ContactID.
func NewContactID(u UUID) ContactID { return ContactID(formatID(PrefixContact, u)) }

// ParseContactID validates s and returns it as a ContactID.
func ParseContactID(s string) (ContactID, error) {
	return parseTyped[ContactID](PrefixContact, "contact_id", s)
}

// UUID returns the underlying UUID.
func (id ContactID) UUID() (UUID, error) { return parseID(PrefixContact, "contact_id", string(id)) }

// AudienceID identifies an audience ("aun_...").
type AudienceID string

// NewAudienceID formats u as an AudienceID.
func NewAudienceID(u UUID) AudienceID { return AudienceID(formatID(PrefixAudience, u)) }

// ParseAudienceID validates s and returns it as an AudienceID.
func ParseAudienceID(s string) (AudienceID, error) {
	return parseTyped[AudienceID](PrefixAudience, "audience_id", s)
}

// UUID returns the underlying UUID.
func (id AudienceID) UUID() (UUID, error) { return parseID(PrefixAudience, "audience_id", string(id)) }

// ImportJobID identifies a contact import job ("cij_...").
type ImportJobID string

// NewImportJobID formats u as an ImportJobID.
func NewImportJobID(u UUID) ImportJobID { return ImportJobID(formatID(PrefixImportJob, u)) }

// ParseImportJobID validates s and returns it as an ImportJobID.
func ParseImportJobID(s string) (ImportJobID, error) {
	return parseTyped[ImportJobID](PrefixImportJob, "import_id", s)
}

// UUID returns the underlying UUID.
func (id ImportJobID) UUID() (UUID, error) { return parseID(PrefixImportJob, "import_id", string(id)) }

// PrivacyExportID identifies an export of an organization's or a user's data.
type PrivacyExportID string

// NewPrivacyExportID formats u as a PrivacyExportID.
func NewPrivacyExportID(u UUID) PrivacyExportID {
	return PrivacyExportID(formatID(PrefixExport, u))
}

// ParsePrivacyExportID validates s and returns it as a PrivacyExportID.
func ParsePrivacyExportID(s string) (PrivacyExportID, error) {
	return parseTyped[PrivacyExportID](PrefixExport, "export_id", s)
}

// UUID returns the underlying UUID.
func (id PrivacyExportID) UUID() (UUID, error) {
	return parseID(PrefixExport, "export_id", string(id))
}
