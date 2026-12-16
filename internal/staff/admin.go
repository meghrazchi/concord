package staff

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

// RequestIDHeader carries the correlation ID to the core.
const RequestIDHeader = "X-Request-Id"

// MaxPageSize bounds a requested page.
const MaxPageSize = 100

// maxOverrideLifetime is the longest an override may last (the core allows a
// year; checking here too keeps the refusal near the form).
const maxOverrideLifetime = 366 * 24 * time.Hour

type requestIDKey struct{}

// WithRequestID returns a context whose staff calls carry id to the core.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

func requestID(ctx context.Context) string {
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		return id
	}
	return ""
}

// Admin performs the staff operations: each checks the actor's permission,
// validates its input, makes one AdminService call with the staff console's
// service token and logs a write (staff ID, operation, organization, ticket;
// never the reason or a value). The Mail Core audits the call itself and
// re-validates everything.
type Admin struct {
	client corev1connect.AdminServiceClient
	token  string
	log    *slog.Logger
}

// minAdminTokenBytes is the core's lower bound for CONCORD_ADMIN_TOKEN.
const minAdminTokenBytes = 32

// NewAdmin returns an Admin that presents token (CONCORD_ADMIN_TOKEN) to
// client. A nil log discards.
func NewAdmin(client corev1connect.AdminServiceClient, token string, log *slog.Logger) (*Admin, error) {
	if client == nil || len(token) < minAdminTokenBytes {
		return nil, errors.New("staff: an AdminService client and a token of at least 32 bytes are required")
	}
	if log == nil {
		log = logging.Discard()
	}
	return &Admin{client: client, token: token, log: log}, nil
}

func (a *Admin) authorize(actor Actor, permission Permission) error {
	if !actor.Can(permission) {
		return &DeniedError{Permission: permission}
	}
	return nil
}

// prepare sets the service token and the correlation ID on a core request.
func prepare[T any](a *Admin, ctx context.Context, msg *T) *connect.Request[T] { //nolint:revive // context is not first because T leads the generics
	req := connect.NewRequest(msg)
	authn.SetBearerToken(req.Header(), a.token)
	if id := requestID(ctx); id != "" {
		req.Header().Set(RequestIDHeader, id)
	}
	return req
}

func (a *Admin) logWrite(ctx context.Context, operation string, actor Actor, orgID, ticket string, err error) {
	level, outcome := slog.LevelInfo, "ok"
	if err != nil {
		level, outcome = slog.LevelWarn, "failed"
	}
	a.log.Log(ctx, level, "staff write", "operation", operation, "staff_id", logging.Line(actor.ID),
		"org_id", logging.Line(orgID), "ticket", logging.Line(ticket), "outcome", outcome,
		"request_id", logging.Line(requestID(ctx)))
}

func clampPageSize(size int) int32 {
	switch {
	case size < 0:
		return 0
	case size > MaxPageSize:
		return MaxPageSize
	default:
		return int32(size)
	}
}

func expiryProto(expiresAt, now time.Time) (*timestamppb.Timestamp, error) {
	if expiresAt.IsZero() {
		return nil, nil //nolint:nilnil // no expiry is a valid, empty result
	}
	if !expiresAt.After(now) || expiresAt.After(now.Add(maxOverrideLifetime)) {
		return nil, invalid("expires_at", "must be in the future and within a year")
	}
	return timestamppb.New(expiresAt), nil
}

// OrganizationSettings returns every setting of an organization with its
// source and staff override (any staff role); key limits it to one.
func (a *Admin) OrganizationSettings(ctx context.Context, actor Actor, orgID, key string) ([]*corev1.StaffSetting, error) {
	if err := a.authorize(actor, PermRead); err != nil {
		return nil, err
	}
	if err := validateOrgID(orgID); err != nil {
		return nil, err
	}
	if key != "" {
		if err := validateSettingKey(key); err != nil {
			return nil, err
		}
	}
	res, err := a.client.GetOrganizationSettings(ctx, prepare(a, ctx, &corev1.GetOrganizationSettingsRequest{OrgId: orgID, StaffId: actor.ID, Key: key}))
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg.GetSettings(), nil
}

// SettingOverride is a staff override of one setting.
type SettingOverride struct {
	OrgID string
	Key   string
	// Value is a decoded JSON value: bool, float64, string.
	Value any
	Justification
	// ExpiresAt ends the override; zero means none.
	ExpiresAt time.Time
}

// SetSettingOverride makes a staff override (admin role).
func (a *Admin) SetSettingOverride(ctx context.Context, actor Actor, in SettingOverride) (*corev1.StaffSetting, error) {
	if err := a.authorize(actor, PermSettingsWrite); err != nil {
		return nil, err
	}
	value, err := settingValue(in.Value)
	if err == nil {
		err = errors.Join(validateOrgID(in.OrgID), validateSettingKey(in.Key), in.validate())
	}
	var expiry *timestamppb.Timestamp
	if err == nil {
		expiry, err = expiryProto(in.ExpiresAt, time.Now())
	}
	if err != nil {
		return nil, firstInvalid(err)
	}
	res, err := a.client.SetSettingOverride(ctx, prepare(a, ctx, &corev1.SetSettingOverrideRequest{
		OrgId: in.OrgID, Key: in.Key, Value: value, Reason: in.Reason, Ticket: in.Ticket, ExpireTime: expiry,
		StaffId: actor.ID, RequestId: requestID(ctx),
	}))
	a.logWrite(ctx, "settings.override", actor, in.OrgID, in.Ticket, err)
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg.GetSetting(), nil
}

// ClearSettingOverride removes a staff override (admin role).
func (a *Admin) ClearSettingOverride(ctx context.Context, actor Actor, orgID, key string, why Justification) (*corev1.StaffSetting, error) {
	if err := a.authorize(actor, PermSettingsWrite); err != nil {
		return nil, err
	}
	if err := errors.Join(validateOrgID(orgID), validateSettingKey(key), why.validate()); err != nil {
		return nil, firstInvalid(err)
	}
	res, err := a.client.ClearSettingOverride(ctx, prepare(a, ctx, &corev1.ClearSettingOverrideRequest{
		OrgId: orgID, Key: key, Reason: why.Reason, Ticket: why.Ticket, StaffId: actor.ID, RequestId: requestID(ctx),
	}))
	a.logWrite(ctx, "settings.clear_override", actor, orgID, why.Ticket, err)
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg.GetSetting(), nil
}

// SetPlatformSetting sets the platform value of a setting; a nil value
// removes it (admin role).
func (a *Admin) SetPlatformSetting(ctx context.Context, actor Actor, key string, value any, why Justification) (*corev1.SetPlatformSettingResponse, error) {
	if err := a.authorize(actor, PermPlatformSettingsWrite); err != nil {
		return nil, err
	}
	protoValue, err := settingValue(value)
	if err == nil {
		err = errors.Join(validateSettingKey(key), why.validate())
	}
	if err != nil {
		return nil, firstInvalid(err)
	}
	res, err := a.client.SetPlatformSetting(ctx, prepare(a, ctx, &corev1.SetPlatformSettingRequest{
		Key: key, Value: protoValue, StaffId: actor.ID, RequestId: requestID(ctx),
	}))
	a.logWrite(ctx, "platform_settings.set", actor, "", why.Ticket, err)
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg, nil
}

// settingValue converts a decoded JSON scalar (or null) to a proto Value.
func settingValue(value any) (*structpb.Value, error) {
	switch value.(type) {
	case nil, bool, float64, string:
	default:
		return nil, invalid("value", "must be a number, true or false, text or null")
	}
	protoValue, err := structpb.NewValue(value)
	if err != nil {
		return nil, invalid("value", "must be a number, true or false, text or null")
	}
	return protoValue, nil
}

// firstInvalid returns the first *InvalidError of a joined error, so the
// adapters report one field.
func firstInvalid(err error) error {
	if invalidErr, ok := errors.AsType[*InvalidError](err); ok {
		return invalidErr
	}
	return err
}

// SuspensionCodes are the accepted reasons of a suspension.
var SuspensionCodes = map[string]corev1.SuspensionCode{
	"abuse": corev1.SuspensionCode_SUSPENSION_CODE_ABUSE, "payment": corev1.SuspensionCode_SUSPENSION_CODE_PAYMENT,
	"legal": corev1.SuspensionCode_SUSPENSION_CODE_LEGAL, "security": corev1.SuspensionCode_SUSPENSION_CODE_SECURITY,
	"customer_request": corev1.SuspensionCode_SUSPENSION_CODE_CUSTOMER_REQUEST,
}

// SuspendOrganization suspends an organization (abuse and admin roles). The
// core's request has no reason or ticket field, so they are required here and
// logged (ticket only) with the call.
func (a *Admin) SuspendOrganization(ctx context.Context, actor Actor, orgID, code string, why Justification) (*corev1.Organization, error) {
	if err := a.authorize(actor, PermOrgSuspend); err != nil {
		return nil, err
	}
	suspension, known := SuspensionCodes[code]
	if !known {
		return nil, invalid("code", "must be abuse, payment, legal, security or customer_request")
	}
	if err := errors.Join(validateOrgID(orgID), why.validate()); err != nil {
		return nil, firstInvalid(err)
	}
	res, err := a.client.SuspendOrganization(ctx, prepare(a, ctx, &corev1.SuspendOrganizationRequest{OrgId: orgID, Code: suspension, RequestId: requestID(ctx)}))
	a.logWrite(ctx, "org.suspend", actor, orgID, why.Ticket, err)
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg.GetOrganization(), nil
}

// ResumeOrganization lifts a suspension (admin role).
func (a *Admin) ResumeOrganization(ctx context.Context, actor Actor, orgID string, why Justification) (*corev1.Organization, error) {
	if err := a.authorize(actor, PermOrgLifecycle); err != nil {
		return nil, err
	}
	if err := errors.Join(validateOrgID(orgID), why.validate()); err != nil {
		return nil, firstInvalid(err)
	}
	res, err := a.client.ResumeOrganization(ctx, prepare(a, ctx, &corev1.ResumeOrganizationRequest{OrgId: orgID, RequestId: requestID(ctx)}))
	a.logWrite(ctx, "org.resume", actor, orgID, why.Ticket, err)
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg.GetOrganization(), nil
}

// RestoreOrganization cancels a pending deletion (admin role).
func (a *Admin) RestoreOrganization(ctx context.Context, actor Actor, orgID string, why Justification) (*corev1.Organization, error) {
	if err := a.authorize(actor, PermOrgLifecycle); err != nil {
		return nil, err
	}
	if err := errors.Join(validateOrgID(orgID), why.validate()); err != nil {
		return nil, firstInvalid(err)
	}
	res, err := a.client.RestoreOrganization(ctx, prepare(a, ctx, &corev1.RestoreOrganizationRequest{OrgId: orgID, RequestId: requestID(ctx)}))
	a.logWrite(ctx, "org.restore", actor, orgID, why.Ticket, err)
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg.GetOrganization(), nil
}

// SetOrganizationPlan assigns a catalog plan (admin role).
func (a *Admin) SetOrganizationPlan(ctx context.Context, actor Actor, orgID, plan string, why Justification) (*corev1.Organization, error) {
	if err := a.authorize(actor, PermOrgPlan); err != nil {
		return nil, err
	}
	if !planNamePattern.MatchString(plan) {
		return nil, invalid("plan", "must be a plan name of the catalog, for example starter")
	}
	if err := errors.Join(validateOrgID(orgID), why.validate()); err != nil {
		return nil, firstInvalid(err)
	}
	res, err := a.client.SetOrganizationPlan(ctx, prepare(a, ctx, &corev1.SetOrganizationPlanRequest{OrgId: orgID, Plan: plan, RequestId: requestID(ctx)}))
	a.logWrite(ctx, "org.set_plan", actor, orgID, why.Ticket, err)
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg.GetOrganization(), nil
}

// DisputePage is one page of the dispute list.
type DisputePage struct {
	Disputes      []*corev1.StaffDomainDispute
	NextPageToken string
}

// ListDomainDisputes lists disputes, oldest first (abuse and admin roles).
// status is "" for all.
func (a *Admin) ListDomainDisputes(ctx context.Context, actor Actor, status string, pageSize int, pageToken string) (DisputePage, error) {
	if err := a.authorize(actor, PermDisputesRead); err != nil {
		return DisputePage{}, err
	}
	var filter corev1.DomainDisputeStatus
	if status != "" {
		var known bool
		if filter, known = disputeStatusByName(status); !known {
			return DisputePage{}, invalid("status", "must be one of the dispute statuses, for example open")
		}
	}
	res, err := a.client.ListDomainDisputes(ctx, prepare(a, ctx, &corev1.ListDomainDisputesRequest{
		StaffId: actor.ID, Status: filter, PageSize: clampPageSize(pageSize), PageToken: pageToken,
	}))
	if err != nil {
		return DisputePage{}, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return DisputePage{Disputes: res.Msg.GetDisputes(), NextPageToken: res.Msg.GetNextPageToken()}, nil
}

func disputeStatusByName(name string) (corev1.DomainDisputeStatus, bool) {
	value, ok := corev1.DomainDisputeStatus_value["DOMAIN_DISPUTE_STATUS_"+strings.ToUpper(name)]
	if !ok || value == 0 {
		return 0, false
	}
	return corev1.DomainDisputeStatus(value), true
}

// GetDomainDispute returns a dispute with the evidence the verifier finds now
// (abuse and admin roles).
func (a *Admin) GetDomainDispute(ctx context.Context, actor Actor, disputeID string) (*corev1.GetDomainDisputeResponse, error) {
	if err := a.authorize(actor, PermDisputesRead); err != nil {
		return nil, err
	}
	if !disputeIDPattern.MatchString(disputeID) {
		return nil, invalid("dispute_id", "must be a dispute ID such as dsp_abc123")
	}
	res, err := a.client.GetDomainDispute(ctx, prepare(a, ctx, &corev1.GetDomainDisputeRequest{DisputeId: disputeID, StaffId: actor.ID}))
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg, nil
}

// DisputeDecisions are the accepted decisions.
var DisputeDecisions = map[string]corev1.DisputeDecision{
	"transfer": corev1.DisputeDecision_DISPUTE_DECISION_TRANSFER,
	"reject":   corev1.DisputeDecision_DISPUTE_DECISION_REJECT,
}

// ResolveDomainDispute decides a dispute (abuse and admin roles).
func (a *Admin) ResolveDomainDispute(ctx context.Context, actor Actor, disputeID, decision string, why Justification) (*corev1.StaffDomainDispute, error) {
	if err := a.authorize(actor, PermDisputesResolve); err != nil {
		return nil, err
	}
	parsed, known := DisputeDecisions[decision]
	if !known {
		return nil, invalid("decision", "must be transfer or reject")
	}
	if !disputeIDPattern.MatchString(disputeID) {
		return nil, invalid("dispute_id", "must be a dispute ID such as dsp_abc123")
	}
	if err := why.validate(); err != nil {
		return nil, err
	}
	res, err := a.client.ResolveDomainDispute(ctx, prepare(a, ctx, &corev1.ResolveDomainDisputeRequest{
		DisputeId: disputeID, Decision: parsed, Reason: why.Reason, Ticket: why.Ticket, StaffId: actor.ID,
	}))
	a.logWrite(ctx, "domain_dispute.resolve", actor, "", why.Ticket, err)
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg.GetDispute(), nil
}

// CreditLedger returns an organization's balance and ledger page (any role).
func (a *Admin) CreditLedger(ctx context.Context, actor Actor, orgID string, pageSize int, pageToken string) (*corev1.ListOrganizationCreditLedgerResponse, error) {
	if err := a.authorize(actor, PermRead); err != nil {
		return nil, err
	}
	if err := validateOrgID(orgID); err != nil {
		return nil, err
	}
	res, err := a.client.ListOrganizationCreditLedger(ctx, prepare(a, ctx, &corev1.ListOrganizationCreditLedgerRequest{
		OrgId: orgID, PageSize: clampPageSize(pageSize), PageToken: pageToken, StaffId: actor.ID,
	}))
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg, nil
}

// CreditGrant is a gift credit.
type CreditGrant struct {
	OrgID string
	// Amount is in the smallest currency unit; positive.
	Amount int64
	Justification
	// ExpiresAt ends the credit; zero means none.
	ExpiresAt      time.Time
	IdempotencyKey string
}

// GrantCredit adds a gift credit (admin role). created is false for a
// repeated idempotency key.
func (a *Admin) GrantCredit(ctx context.Context, actor Actor, in CreditGrant) (entry *corev1.CreditEntry, created bool, err error) {
	if err := a.authorize(actor, PermCreditsWrite); err != nil {
		return nil, false, err
	}
	var expiry *timestamppb.Timestamp
	err = errors.Join(validateOrgID(in.OrgID), in.validate(), validateIdempotencyKey(in.IdempotencyKey))
	if err == nil && in.Amount <= 0 {
		err = invalid("amount", "must be a positive amount in the smallest currency unit")
	}
	if err == nil {
		expiry, err = expiryProto(in.ExpiresAt, time.Now())
	}
	if err != nil {
		return nil, false, firstInvalid(err)
	}
	res, err := a.client.GrantCredit(ctx, prepare(a, ctx, &corev1.GrantCreditRequest{
		OrgId: in.OrgID, Amount: in.Amount, Reason: in.Reason, Ticket: in.Ticket, ExpireTime: expiry,
		IdempotencyKey: in.IdempotencyKey, StaffId: actor.ID,
	}))
	a.logWrite(ctx, "credits.grant", actor, in.OrgID, in.Ticket, err)
	if err != nil {
		return nil, false, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg.GetEntry(), res.Msg.GetCreated(), nil
}

// ReverseCredit reverses a gift or purchase entry (admin role).
func (a *Admin) ReverseCredit(ctx context.Context, actor Actor, orgID, entryID, idempotencyKey string, why Justification) (entry *corev1.CreditEntry, created bool, err error) {
	if err := a.authorize(actor, PermCreditsWrite); err != nil {
		return nil, false, err
	}
	err = errors.Join(validateOrgID(orgID), why.validate(), validateIdempotencyKey(idempotencyKey))
	if err == nil && !creditEntryPattern.MatchString(entryID) {
		err = invalid("entry_id", "must be a ledger entry ID such as cre_abc123")
	}
	if err != nil {
		return nil, false, firstInvalid(err)
	}
	res, err := a.client.ReverseCreditEntry(ctx, prepare(a, ctx, &corev1.ReverseCreditEntryRequest{
		OrgId: orgID, EntryId: entryID, Reason: why.Reason, Ticket: why.Ticket, IdempotencyKey: idempotencyKey, StaffId: actor.ID,
	}))
	a.logWrite(ctx, "credits.reverse", actor, orgID, why.Ticket, err)
	if err != nil {
		return nil, false, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg.GetEntry(), res.Msg.GetCreated(), nil
}

// SyncPaymentMethods applies the catalog's payment methods to the billing
// provider (admin role). A dry run needs no justification and changes
// nothing.
func (a *Admin) SyncPaymentMethods(ctx context.Context, actor Actor, dryRun bool, why Justification) (*corev1.SyncBillingPaymentMethodsResponse, error) {
	if err := a.authorize(actor, PermBillingSync); err != nil {
		return nil, err
	}
	if !dryRun {
		if err := why.validate(); err != nil {
			return nil, err
		}
	}
	res, err := a.client.SyncBillingPaymentMethods(ctx, prepare(a, ctx, &corev1.SyncBillingPaymentMethodsRequest{StaffId: actor.ID, DryRun: dryRun}))
	if !dryRun {
		a.logWrite(ctx, "billing.sync_payment_methods", actor, "", why.Ticket, err)
	}
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg, nil
}
