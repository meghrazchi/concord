package rpc

import (
	"context"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// CreditUseCases is what the CreditService handler needs (implemented by
// *credits.Service). The use case checks the scope of each call.
type CreditUseCases interface {
	// Get returns the caller's balance.
	Get(ctx context.Context, p model.Principal) (credits.Overview, error)
	// List returns a page of the caller's ledger, newest first.
	List(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.CreditEntry], error)
}

// StaffCreditUseCases is what the credit RPCs of AdminService need
// (implemented by *credits.Service). The use case checks the staff role.
type StaffCreditUseCases interface {
	Grant(ctx context.Context, staff settings.Staff, in credits.GrantInput) (model.CreditEntry, bool, error)
	Reverse(ctx context.Context, staff settings.Staff, in credits.ReverseInput) (model.CreditEntry, bool, error)
	StaffLedger(ctx context.Context, staff settings.Staff, orgID model.OrgID, page model.PageRequest) (credits.Overview, model.Page[model.CreditEntry], error)
}

var (
	_ CreditUseCases      = (*credits.Service)(nil)
	_ StaffCreditUseCases = (*credits.Service)(nil)
)

// CreditHandler implements corev1connect.CreditServiceHandler.
type CreditHandler struct {
	uc  CreditUseCases
	log *slog.Logger
}

var _ corev1connect.CreditServiceHandler = (*CreditHandler)(nil)

// NewCreditHandler returns the handler (log may be nil).
func NewCreditHandler(uc CreditUseCases, log *slog.Logger) *CreditHandler {
	return &CreditHandler{uc: uc, log: orDiscard(log)}
}

func creditEntryMessage(entry *model.CreditEntry) *corev1.CreditEntry {
	out := &corev1.CreditEntry{
		Id: string(entry.ID), Kind: string(entry.Kind), Amount: entry.Amount, BalanceAfter: entry.BalanceAfter,
		Currency: entry.Currency, ActorType: string(entry.ActorType), Reason: entry.Reason,
		Reverses: string(entry.Reverses), CreateTime: timestamppb.New(entry.CreatedAt),
	}
	if !entry.ExpiresAt.IsZero() {
		out.ExpireTime = timestamppb.New(entry.ExpiresAt)
	}
	return out
}

func creditEntryMessages(entries []model.CreditEntry) []*corev1.CreditEntry {
	out := make([]*corev1.CreditEntry, len(entries))
	for i := range entries {
		out[i] = creditEntryMessage(&entries[i])
	}
	return out
}

func optionalTimestamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// GetCredits returns the caller's balance (credits:read).
func (h *CreditHandler) GetCredits(ctx context.Context, _ *connect.Request[corev1.GetCreditsRequest]) (*connect.Response[corev1.GetCreditsResponse], error) {
	const proc = corev1connect.CreditServiceGetCreditsProcedure
	principal, err := RequirePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	overview, err := h.uc.Get(ctx, principal)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetCreditsResponse{
		Balance: overview.Balance, Currency: overview.Currency,
		NextExpiryTime: optionalTimestamp(overview.NextExpiry.At), NextExpiryAmount: overview.NextExpiry.Amount,
	}), nil
}

// ListCreditLedger lists the caller's ledger, newest first (credits:read).
func (h *CreditHandler) ListCreditLedger(ctx context.Context, req *connect.Request[corev1.ListCreditLedgerRequest]) (*connect.Response[corev1.ListCreditLedgerResponse], error) {
	const proc = corev1connect.CreditServiceListCreditLedgerProcedure
	principal, err := RequirePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.List(ctx, principal, model.PageRequest{Size: int(req.Msg.GetPageSize()), Cursor: req.Msg.GetPageToken()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ListCreditLedgerResponse{Entries: creditEntryMessages(page.Items), NextPageToken: page.NextCursor}), nil
}

// WithCredits turns on the credit RPCs (GrantCredit, ReverseCreditEntry and
// ListOrganizationCreditLedger); without it they answer NOT_FOUND. It
// returns h.
func (h *AdminHandler) WithCredits(uc StaffCreditUseCases) *AdminHandler {
	h.credits = uc
	return h
}

// admitCreditStaff admits the admin service and names the staff acting for
// it. Until the platform_staff table of ADR-026 exists the admin service
// token is the staff admin role; the use case still checks the role, so a
// narrower role added later is refused writes there.
func (h *AdminHandler) admitCreditStaff(ctx context.Context, proc, staffID string) (settings.Staff, error) {
	svc, err := RequireServicePrincipal(ctx)
	if err == nil && svc.Name != AdminService {
		err = model.ErrPermissionDenied
	}
	if err == nil && h.credits == nil {
		err = model.ErrNotFound
	}
	if err != nil {
		return settings.Staff{}, identFail(ctx, h.log, proc, err)
	}
	return settings.Staff{ID: staffID, Role: settings.StaffAdmin}, nil
}

func parseCreditOrg(orgID string) (model.OrgID, error) {
	return model.ParseOrgID(orgID) //nolint:wrapcheck // the handler maps the error with identFail
}

// GrantCredit adds a gift credit (staff admin role).
func (h *AdminHandler) GrantCredit(ctx context.Context, req *connect.Request[corev1.GrantCreditRequest]) (*connect.Response[corev1.GrantCreditResponse], error) {
	const proc = corev1connect.AdminServiceGrantCreditProcedure
	msg := req.Msg
	staff, err := h.admitCreditStaff(ctx, proc, msg.GetStaffId())
	if err != nil {
		return nil, err
	}
	orgID, err := parseCreditOrg(msg.GetOrgId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	var expiresAt time.Time
	if msg.GetExpireTime() != nil {
		expiresAt = msg.GetExpireTime().AsTime()
	}
	entry, created, err := h.credits.Grant(ctx, staff, credits.GrantInput{
		OrgID: orgID, Amount: msg.GetAmount(), Reason: msg.GetReason(), Ticket: msg.GetTicket(),
		ExpiresAt: expiresAt, IdempotencyKey: msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GrantCreditResponse{Entry: creditEntryMessage(&entry), Created: created}), nil
}

// ReverseCreditEntry appends the reversal of a gift or purchase (staff
// admin role).
func (h *AdminHandler) ReverseCreditEntry(ctx context.Context, req *connect.Request[corev1.ReverseCreditEntryRequest]) (*connect.Response[corev1.ReverseCreditEntryResponse], error) {
	const proc = corev1connect.AdminServiceReverseCreditEntryProcedure
	msg := req.Msg
	staff, err := h.admitCreditStaff(ctx, proc, msg.GetStaffId())
	if err != nil {
		return nil, err
	}
	orgID, err := parseCreditOrg(msg.GetOrgId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	entryID, err := model.ParseCreditEntryID(msg.GetEntryId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	entry, created, err := h.credits.Reverse(ctx, staff, credits.ReverseInput{
		OrgID: orgID, EntryID: entryID, Reason: msg.GetReason(), Ticket: msg.GetTicket(), IdempotencyKey: msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ReverseCreditEntryResponse{Entry: creditEntryMessage(&entry), Created: created}), nil
}

// ListOrganizationCreditLedger returns an organization's balance and ledger
// (any staff role).
func (h *AdminHandler) ListOrganizationCreditLedger(ctx context.Context, req *connect.Request[corev1.ListOrganizationCreditLedgerRequest]) (*connect.Response[corev1.ListOrganizationCreditLedgerResponse], error) {
	const proc = corev1connect.AdminServiceListOrganizationCreditLedgerProcedure
	msg := req.Msg
	staff, err := h.admitCreditStaff(ctx, proc, msg.GetStaffId())
	if err != nil {
		return nil, err
	}
	orgID, err := parseCreditOrg(msg.GetOrgId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	overview, page, err := h.credits.StaffLedger(ctx, staff, orgID, model.PageRequest{Size: int(msg.GetPageSize()), Cursor: msg.GetPageToken()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ListOrganizationCreditLedgerResponse{
		Balance: overview.Balance, Currency: overview.Currency,
		NextExpiryTime: optionalTimestamp(overview.NextExpiry.At), NextExpiryAmount: overview.NextExpiry.Amount,
		Entries: creditEntryMessages(page.Items), NextPageToken: page.NextCursor,
	}), nil
}
