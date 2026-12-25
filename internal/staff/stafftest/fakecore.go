// Package stafftest provides a fake Mail Core AdminService for the tests of
// the staff adapters.
package stafftest

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/staff"
	"github.com/meghrazchi/concord/internal/tools"
)

// Call is one recorded AdminService call.
type Call struct {
	// RPC is the method name, for example "GrantCredit".
	RPC string
	// Message is the request message.
	Message any
	// Bearer is the Authorization header the call carried.
	Bearer string
	// RequestID is the X-Request-Id header.
	RequestID string
}

// FakeAdmin implements corev1connect.AdminServiceClient. Every method
// records the call and returns Err when set, otherwise a canned response.
// Methods the tests do not use panic through the nil embedded client.
type FakeAdmin struct {
	corev1connect.AdminServiceClient

	// Err is returned by every method when set.
	Err error
	// DisputeContact is the contact of the canned disputes (default
	// "opener@example.org").
	DisputeContact string

	mu    sync.Mutex
	calls []Call
}

// Calls returns the recorded calls.
func (f *FakeAdmin) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// Last returns the most recent call.
func (f *FakeAdmin) Last() Call {
	calls := f.Calls()
	if len(calls) == 0 {
		return Call{}
	}
	return calls[len(calls)-1]
}

func (f *FakeAdmin) record(rpc string, header http.Header, msg any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, Call{RPC: rpc, Message: msg, Bearer: header.Get("Authorization"), RequestID: header.Get("X-Request-Id")})
	return f.Err
}

func (f *FakeAdmin) dispute() *corev1.StaffDomainDispute {
	contact := f.DisputeContact
	if contact == "" {
		contact = "opener@example.org"
	}
	return &corev1.StaffDomainDispute{OrgId: "org_opener", Contact: contact}
}

func cannedOrg(id string) *corev1.Organization { return &corev1.Organization{Id: id, Slug: "acme"} }

// GetOrganizationSettings implements the client.
func (f *FakeAdmin) GetOrganizationSettings(_ context.Context, r *connect.Request[corev1.GetOrganizationSettingsRequest]) (*connect.Response[corev1.GetOrganizationSettingsResponse], error) {
	if err := f.record("GetOrganizationSettings", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetOrganizationSettingsResponse{Settings: []*corev1.StaffSetting{{Setting: &corev1.Setting{Key: "sending.daily_quota"}}}}), nil
}

// SetSettingOverride implements the client.
func (f *FakeAdmin) SetSettingOverride(_ context.Context, r *connect.Request[corev1.SetSettingOverrideRequest]) (*connect.Response[corev1.SetSettingOverrideResponse], error) {
	if err := f.record("SetSettingOverride", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.SetSettingOverrideResponse{Setting: &corev1.StaffSetting{Setting: &corev1.Setting{Key: r.Msg.GetKey()}}}), nil
}

// ClearSettingOverride implements the client.
func (f *FakeAdmin) ClearSettingOverride(_ context.Context, r *connect.Request[corev1.ClearSettingOverrideRequest]) (*connect.Response[corev1.ClearSettingOverrideResponse], error) {
	if err := f.record("ClearSettingOverride", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ClearSettingOverrideResponse{Setting: &corev1.StaffSetting{Setting: &corev1.Setting{Key: r.Msg.GetKey()}}}), nil
}

// SetPlatformSetting implements the client.
func (f *FakeAdmin) SetPlatformSetting(_ context.Context, r *connect.Request[corev1.SetPlatformSettingRequest]) (*connect.Response[corev1.SetPlatformSettingResponse], error) {
	if err := f.record("SetPlatformSetting", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.SetPlatformSettingResponse{Key: r.Msg.GetKey(), Value: r.Msg.GetValue(), PlatformValueSet: true}), nil
}

// SuspendOrganization implements the client.
func (f *FakeAdmin) SuspendOrganization(_ context.Context, r *connect.Request[corev1.SuspendOrganizationRequest]) (*connect.Response[corev1.SuspendOrganizationResponse], error) {
	if err := f.record("SuspendOrganization", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.SuspendOrganizationResponse{Organization: cannedOrg(r.Msg.GetOrgId())}), nil
}

// ResumeOrganization implements the client.
func (f *FakeAdmin) ResumeOrganization(_ context.Context, r *connect.Request[corev1.ResumeOrganizationRequest]) (*connect.Response[corev1.ResumeOrganizationResponse], error) {
	if err := f.record("ResumeOrganization", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ResumeOrganizationResponse{Organization: cannedOrg(r.Msg.GetOrgId())}), nil
}

// RestoreOrganization implements the client.
func (f *FakeAdmin) RestoreOrganization(_ context.Context, r *connect.Request[corev1.RestoreOrganizationRequest]) (*connect.Response[corev1.RestoreOrganizationResponse], error) {
	if err := f.record("RestoreOrganization", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.RestoreOrganizationResponse{Organization: cannedOrg(r.Msg.GetOrgId())}), nil
}

// SetOrganizationPlan implements the client.
func (f *FakeAdmin) SetOrganizationPlan(_ context.Context, r *connect.Request[corev1.SetOrganizationPlanRequest]) (*connect.Response[corev1.SetOrganizationPlanResponse], error) {
	if err := f.record("SetOrganizationPlan", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.SetOrganizationPlanResponse{Organization: cannedOrg(r.Msg.GetOrgId())}), nil
}

// ListDomainDisputes implements the client.
func (f *FakeAdmin) ListDomainDisputes(_ context.Context, r *connect.Request[corev1.ListDomainDisputesRequest]) (*connect.Response[corev1.ListDomainDisputesResponse], error) {
	if err := f.record("ListDomainDisputes", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListDomainDisputesResponse{Disputes: []*corev1.StaffDomainDispute{f.dispute()}}), nil
}

// GetDomainDispute implements the client.
func (f *FakeAdmin) GetDomainDispute(_ context.Context, r *connect.Request[corev1.GetDomainDisputeRequest]) (*connect.Response[corev1.GetDomainDisputeResponse], error) {
	if err := f.record("GetDomainDispute", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetDomainDisputeResponse{Dispute: f.dispute(), DomainExists: true, OwnerOrgId: "org_owner"}), nil
}

// ResolveDomainDispute implements the client.
func (f *FakeAdmin) ResolveDomainDispute(_ context.Context, r *connect.Request[corev1.ResolveDomainDisputeRequest]) (*connect.Response[corev1.ResolveDomainDisputeResponse], error) {
	if err := f.record("ResolveDomainDispute", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ResolveDomainDisputeResponse{Dispute: f.dispute()}), nil
}

// GrantCredit implements the client.
func (f *FakeAdmin) GrantCredit(_ context.Context, r *connect.Request[corev1.GrantCreditRequest]) (*connect.Response[corev1.GrantCreditResponse], error) {
	if err := f.record("GrantCredit", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GrantCreditResponse{Entry: &corev1.CreditEntry{Id: "cre_1", Amount: r.Msg.GetAmount()}, Created: true}), nil
}

// ReverseCreditEntry implements the client.
func (f *FakeAdmin) ReverseCreditEntry(_ context.Context, r *connect.Request[corev1.ReverseCreditEntryRequest]) (*connect.Response[corev1.ReverseCreditEntryResponse], error) {
	if err := f.record("ReverseCreditEntry", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ReverseCreditEntryResponse{Entry: &corev1.CreditEntry{Id: "cre_2"}, Created: true}), nil
}

// ListOrganizationCreditLedger implements the client.
func (f *FakeAdmin) ListOrganizationCreditLedger(_ context.Context, r *connect.Request[corev1.ListOrganizationCreditLedgerRequest]) (*connect.Response[corev1.ListOrganizationCreditLedgerResponse], error) {
	if err := f.record("ListOrganizationCreditLedger", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListOrganizationCreditLedgerResponse{Balance: 500, Currency: "usd"}), nil
}

// ListAuditEvents implements the client.
func (f *FakeAdmin) ListAuditEvents(_ context.Context, r *connect.Request[corev1.ListAuditEventsRequest]) (*connect.Response[corev1.ListAuditEventsResponse], error) {
	if err := f.record("ListAuditEvents", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListAuditEventsResponse{Events: []*corev1.AuditEvent{{Id: "aud_1", Action: "org.suspend"}}}), nil
}

// SyncBillingPaymentMethods implements the client.
func (f *FakeAdmin) SyncBillingPaymentMethods(_ context.Context, r *connect.Request[corev1.SyncBillingPaymentMethodsRequest]) (*connect.Response[corev1.SyncBillingPaymentMethodsResponse], error) {
	if err := f.record("SyncBillingPaymentMethods", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.SyncBillingPaymentMethodsResponse{Applied: !r.Msg.GetDryRun()}), nil
}

// Registry returns the staff tool registry over a fake core, for tests that
// check which tools exist (the parity tests).
func Registry(tb testing.TB) *tools.Registry {
	tb.Helper()
	admin, err := staff.NewAdmin(&FakeAdmin{}, strings.Repeat("t", 32), nil)
	if err != nil {
		tb.Fatalf("stafftest: %v", err)
	}
	registry, err := tools.NewAdminRegistry(admin)
	if err != nil {
		tb.Fatalf("stafftest: %v", err)
	}
	return registry
}
