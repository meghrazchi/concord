package tools

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// Core groups the Mail Core clients the tools and transports use.
type Core struct {
	// Credentials authenticates callers.
	Credentials corev1connect.CredentialServiceClient
	// Messages sends mail and reports delivery.
	Messages corev1connect.MessageServiceClient
	// Domains manages domains and DNS.
	Domains corev1connect.DomainServiceClient
	// DNSProviders publishes DNS plans through connected providers.
	DNSProviders corev1connect.DNSProviderServiceClient
	// Suppressions checks suppression lists.
	Suppressions corev1connect.SuppressionServiceClient
	// Audit records tool calls.
	Audit corev1connect.AuditServiceClient
	// Usage reports metered usage.
	Usage corev1connect.UsageServiceClient
	// Reputation reports the sending reputation.
	Reputation corev1connect.ReputationServiceClient
	// Feedback reports the DMARC and TLS report summaries.
	Feedback corev1connect.FeedbackServiceClient
	// Inbox manages mailboxes, aliases and inbound routes.
	Inbox corev1connect.InboxServiceClient
	// Schedules creates, lists and cancels scheduled sends.
	Schedules corev1connect.ScheduleServiceClient
	// Contacts manages the contact book and audiences.
	Contacts corev1connect.ContactServiceClient
	// Templates validates email templates.
	Templates corev1connect.TemplateServiceClient
	// Campaigns creates campaign drafts and reads campaigns.
	Campaigns corev1connect.CampaignServiceClient
	// Settings reads and changes the organization's settings.
	Settings corev1connect.SettingsServiceClient
	// Credits reads the organization's credit balance.
	Credits corev1connect.CreditServiceClient
}

// NewCore builds every client against the Mail Core at baseURL (for example
// CONCORD_CORE_URL "http://core:8080"). A nil httpClient uses an
// http.Client with a 30 s timeout.
func NewCore(httpClient connect.HTTPClient, baseURL string, opts ...connect.ClientOption) Core {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	return Core{
		Credentials:  corev1connect.NewCredentialServiceClient(httpClient, baseURL, opts...),
		Messages:     corev1connect.NewMessageServiceClient(httpClient, baseURL, opts...),
		Domains:      corev1connect.NewDomainServiceClient(httpClient, baseURL, opts...),
		DNSProviders: corev1connect.NewDNSProviderServiceClient(httpClient, baseURL, opts...),
		Suppressions: corev1connect.NewSuppressionServiceClient(httpClient, baseURL, opts...),
		Audit:        corev1connect.NewAuditServiceClient(httpClient, baseURL, opts...),
		Usage:        corev1connect.NewUsageServiceClient(httpClient, baseURL, opts...),
		Reputation:   corev1connect.NewReputationServiceClient(httpClient, baseURL, opts...),
		Feedback:     corev1connect.NewFeedbackServiceClient(httpClient, baseURL, opts...),
		Inbox:        corev1connect.NewInboxServiceClient(httpClient, baseURL, opts...),
		Schedules:    corev1connect.NewScheduleServiceClient(httpClient, baseURL, opts...),
		Contacts:     corev1connect.NewContactServiceClient(httpClient, baseURL, opts...),
		Templates:    corev1connect.NewTemplateServiceClient(httpClient, baseURL, opts...),
		Campaigns:    corev1connect.NewCampaignServiceClient(httpClient, baseURL, opts...),
		Settings:     corev1connect.NewSettingsServiceClient(httpClient, baseURL, opts...),
		Credits:      corev1connect.NewCreditServiceClient(httpClient, baseURL, opts...),
	}
}

// coreRequest wraps msg with the caller's bearer, request ID and audience.
func coreRequest[T any](call Call, msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	setCallHeaders(req.Header(), call)
	return req
}

// setCallHeaders sets the headers every Mail Core request of a call
// carries.
func setCallHeaders(h http.Header, call Call) {
	authn.SetBearerToken(h, call.Bearer)
	if call.RequestID != "" {
		h.Set(RequestIDHeader, call.RequestID)
	}
	if call.Audience != "" {
		h.Set(authn.ResourceHeader, call.Audience)
	}
}

// decodeInput strictly decodes validated input into dst.
func decodeInput(input json.RawMessage, dst any) error {
	dec := json.NewDecoder(strings.NewReader(string(input)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return NewToolError(ReasonInvalidArgument, "The tool input does not match the input schema.")
	}
	return nil
}

// timeString formats ts as RFC 3339 UTC, or "" when unset.
func timeString(ts *timestamppb.Timestamp) string {
	if ts == nil || !ts.IsValid() {
		return ""
	}
	return ts.AsTime().UTC().Format(time.RFC3339)
}

// enumName turns "RECIPIENT_STATUS_QUEUED" into "queued" given the prefix.
func enumName(s, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(s, prefix))
}
