package rpc

import (
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// Conversions between proto and model types for the identity services
// (credentials, domains, suppressions, audit). Helper names carry an
// "ident" prefix so they cannot collide with the message handlers' helpers.

func identTimestamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func identPageRequest(p *corev1.PageRequest) model.PageRequest {
	return model.PageRequest{Size: int(p.GetPageSize()), Cursor: p.GetPageToken()}
}

func identPageResponse(next string) *corev1.PageResponse {
	return &corev1.PageResponse{NextPageToken: next}
}

func identDuration(d *durationpb.Duration) (time.Duration, error) {
	if d == nil {
		return 0, nil
	}
	if err := d.CheckValid(); err != nil {
		return 0, model.Invalid("duration", "must be a valid duration")
	}
	return d.AsDuration(), nil
}

var credentialKinds = map[corev1.CredentialKind]model.CredentialKind{
	corev1.CredentialKind_CREDENTIAL_KIND_LIVE:    model.CredentialLive,
	corev1.CredentialKind_CREDENTIAL_KIND_TEST:    model.CredentialTest,
	corev1.CredentialKind_CREDENTIAL_KIND_SMTP:    model.CredentialSMTP,
	corev1.CredentialKind_CREDENTIAL_KIND_MCP:     model.CredentialMCP,
	corev1.CredentialKind_CREDENTIAL_KIND_MAILBOX: model.CredentialMailbox,
}

func identKindFromProto(k corev1.CredentialKind) model.CredentialKind { return credentialKinds[k] }

func identKindToProto(k model.CredentialKind) corev1.CredentialKind {
	for pk, mk := range credentialKinds {
		if mk == k {
			return pk
		}
	}
	return corev1.CredentialKind_CREDENTIAL_KIND_UNSPECIFIED
}

func identScopes(scopes []model.Scope) []string {
	out := make([]string, len(scopes))
	for i, s := range scopes {
		out[i] = string(s)
	}
	return out
}

func identPrincipal(principal model.Principal) *corev1.Principal {
	return &corev1.Principal{
		OrgId:        string(principal.OrgID),
		CredentialId: string(principal.CredentialID),
		Kind:         identKindToProto(principal.Kind),
		Scopes:       identScopes(principal.Scopes),
		DomainId:     string(principal.DomainID),
		AllowedFrom:  principal.AllowedFrom,
		GrantId:      string(principal.GrantID),
		UserId:       string(principal.UserID),

		DeviceCredentialId: string(principal.DeviceCredentialID),
		MailboxId:          string(principal.MailboxID),
	}
}

func identCredential(credential *model.Credential) *corev1.Credential {
	return &corev1.Credential{
		Id:           string(credential.ID),
		Name:         credential.Name,
		Kind:         identKindToProto(credential.Kind),
		Prefix:       authn.Prefix(authn.Kind(credential.Kind), credential.KeyID),
		Scopes:       identScopes(credential.Scopes),
		DomainId:     string(credential.DomainID),
		AllowedFrom:  credential.AllowedFrom,
		CreateTime:   identTimestamp(credential.CreatedAt),
		LastUsedTime: identTimestamp(credential.LastUsedAt),
		RevokeTime:   identTimestamp(credential.RevokedAt),
	}
}

var domainStatuses = map[model.DomainStatus]corev1.DomainStatus{
	model.DomainPending:     corev1.DomainStatus_DOMAIN_STATUS_PENDING,
	model.DomainActive:      corev1.DomainStatus_DOMAIN_STATUS_ACTIVE,
	model.DomainDegradedDNS: corev1.DomainStatus_DOMAIN_STATUS_DEGRADED_DNS,
	model.DomainPaused:      corev1.DomainStatus_DOMAIN_STATUS_PAUSED,
	model.DomainSuspended:   corev1.DomainStatus_DOMAIN_STATUS_SUSPENDED,
}

var dkimModes = map[model.DKIMMode]corev1.DKIMMode{
	model.DKIMModeDirect:    corev1.DKIMMode_DKIM_MODE_DIRECT,
	model.DKIMModeDelegated: corev1.DKIMMode_DKIM_MODE_DELEGATED,
}

// modelDKIMMode is the model mode of a request's mode; unknown values map to
// the empty mode, which the domain service refuses.
func modelDKIMMode(mode corev1.DKIMMode) model.DKIMMode {
	for m, wire := range dkimModes {
		if wire == mode {
			return m
		}
	}
	return ""
}

func identDomain(dom *model.Domain) *corev1.Domain {
	return &corev1.Domain{
		Id:         string(dom.ID),
		Name:       dom.Name,
		Status:     domainStatuses[dom.Status],
		CreateTime: identTimestamp(dom.CreatedAt),
		VerifyTime: identTimestamp(dom.VerifiedAt),
		DkimMode:   dkimModes[dom.DKIMMode.Effective()],

		TrackingEnabled: dom.TrackingEnabled, TrackingCertificateReady: dom.TrackingCertificateReady,
		BimiLogoUrl: dom.BIMILogoURL, BimiCertificateUrl: dom.BIMICertificateURL,
		OwnershipInherited: dom.OwnershipInherited, PausedReason: dom.PausedReason,
	}
}

var recordPurposes = map[model.DNSRecordPurpose]corev1.DNSRecordPurpose{
	model.DNSOwnership:    corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_OWNERSHIP,
	model.DNSSPF:          corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_SPF,
	model.DNSDKIM:         corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_DKIM,
	model.DNSDMARC:        corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_DMARC,
	model.DNSReturnPath:   corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_RETURN_PATH,
	model.DNSMX:           corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_MX,
	model.DNSMTASTS:       corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_MTA_STS,
	model.DNSTLSRPT:       corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_TLS_RPT,
	model.DNSClientConfig: corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_CLIENT_CONFIG,
	model.DNSTracking:     corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_TRACKING,
	model.DNSBIMI:         corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_BIMI,
}

var recordTypes = map[model.DNSRecordType]corev1.DNSRecordType{
	model.DNSTypeTXT:   corev1.DNSRecordType_DNS_RECORD_TYPE_TXT,
	model.DNSTypeCNAME: corev1.DNSRecordType_DNS_RECORD_TYPE_CNAME,
	model.DNSTypeMX:    corev1.DNSRecordType_DNS_RECORD_TYPE_MX,
	model.DNSTypeSRV:   corev1.DNSRecordType_DNS_RECORD_TYPE_SRV,
}

var checkStatuses = map[model.DNSCheckStatus]corev1.DNSCheckStatus{
	model.DNSCheckPending:  corev1.DNSCheckStatus_DNS_CHECK_STATUS_PENDING,
	model.DNSCheckVerified: corev1.DNSCheckStatus_DNS_CHECK_STATUS_VERIFIED,
	model.DNSCheckMissing:  corev1.DNSCheckStatus_DNS_CHECK_STATUS_MISSING,
	model.DNSCheckMismatch: corev1.DNSCheckStatus_DNS_CHECK_STATUS_MISMATCH,
	model.DNSCheckError:    corev1.DNSCheckStatus_DNS_CHECK_STATUS_ERROR,
}

func identRecord(r *model.DNSRecord) *corev1.DNSRecord {
	return &corev1.DNSRecord{
		Purpose:  recordPurposes[r.Purpose],
		Type:     recordTypes[r.Type],
		Name:     r.Name,
		Value:    r.Value,
		Priority: uint32(r.Priority),
		Ttl:      r.TTL,
		Required: r.Required,
	}
}

func identRecords(rs []model.DNSRecord) []*corev1.DNSRecord {
	out := make([]*corev1.DNSRecord, len(rs))
	for i := range rs {
		out[i] = identRecord(&rs[i])
	}
	return out
}

func identChecks(cs []model.DNSCheck) []*corev1.DNSRecordCheck {
	out := make([]*corev1.DNSRecordCheck, len(cs))
	for i := range cs {
		out[i] = &corev1.DNSRecordCheck{
			Record:         identRecord(&cs[i].Record),
			Status:         checkStatuses[cs[i].Status],
			ObservedValues: append([]string(nil), cs[i].Observed...),
			Fix:            cs[i].Fix,
			CheckTime:      identTimestamp(cs[i].CheckedAt),
		}
	}
	return out
}

var suppressionReasons = map[corev1.SuppressionReason]model.SuppressionReason{
	corev1.SuppressionReason_SUPPRESSION_REASON_HARD_BOUNCE:  model.SuppressHardBounce,
	corev1.SuppressionReason_SUPPRESSION_REASON_COMPLAINT:    model.SuppressComplaint,
	corev1.SuppressionReason_SUPPRESSION_REASON_UNSUBSCRIBED: model.SuppressUnsubscribed,
	corev1.SuppressionReason_SUPPRESSION_REASON_VIRUS_SENDER: model.SuppressVirusSender,
	corev1.SuppressionReason_SUPPRESSION_REASON_MANUAL:       model.SuppressManual,
}

// identReasonFromProto maps UNSPECIFIED to "" and unknown values to an
// invalid reason the use case rejects.
func identReasonFromProto(r corev1.SuppressionReason) model.SuppressionReason {
	if r == corev1.SuppressionReason_SUPPRESSION_REASON_UNSPECIFIED {
		return ""
	}
	if m, ok := suppressionReasons[r]; ok {
		return m
	}
	return "unknown"
}

func identReasonToProto(r model.SuppressionReason) corev1.SuppressionReason {
	for pr, mr := range suppressionReasons {
		if mr == r {
			return pr
		}
	}
	return corev1.SuppressionReason_SUPPRESSION_REASON_UNSPECIFIED
}

// identStreamFromProto maps UNSPECIFIED to model.StreamAll and unknown
// values to an invalid stream the use case rejects.
func identStreamFromProto(s corev1.Stream) model.Stream {
	switch s {
	case corev1.Stream_STREAM_UNSPECIFIED:
		return model.StreamAll
	case corev1.Stream_STREAM_TRANSACTIONAL:
		return model.StreamTransactional
	case corev1.Stream_STREAM_MARKETING:
		return model.StreamMarketing
	default:
		return "unknown"
	}
}

func identStreamToProto(s model.Stream) corev1.Stream {
	switch s {
	case model.StreamTransactional:
		return corev1.Stream_STREAM_TRANSACTIONAL
	case model.StreamMarketing:
		return corev1.Stream_STREAM_MARKETING
	default:
		return corev1.Stream_STREAM_UNSPECIFIED
	}
}

func identSuppression(s *model.Suppression) *corev1.Suppression {
	return &corev1.Suppression{
		Id:         string(s.ID),
		Email:      s.Email,
		Reason:     identReasonToProto(s.Reason),
		Stream:     identStreamToProto(s.Stream),
		Detail:     s.Detail,
		CreateTime: identTimestamp(s.CreatedAt),
	}
}
