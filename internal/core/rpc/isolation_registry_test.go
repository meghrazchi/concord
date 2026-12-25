package rpc_test

import (
	"context"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// isolationOutcome is what an RPC must do when a caller of one organization
// names the resources of another.
type isolationOutcome int

const (
	// outcomeDenied: the call fails with NOT_FOUND or PERMISSION_DENIED. A
	// resource of another tenant never exists for the caller.
	outcomeDenied isolationOutcome = iota
	// outcomeScoped: the call succeeds but acts on the caller's own tenant
	// only (a list, a usage figure, a check): the answer holds none of the
	// other organization's data.
	outcomeScoped
	// outcomeRefusedKey: the RPC accepts only another kind of credential (a
	// mailbox app password), so the caller's API key is UNAUTHENTICATED.
	outcomeRefusedKey
)

// isolationAttack calls one RPC as caller, naming the resources of victim.
type isolationAttack func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error)

// isolationEntry says how one RPC is proved tenant-isolated. Exactly one of
// attack and coveredBy is set.
type isolationEntry struct {
	outcome isolationOutcome
	// codes are the error codes an outcomeDenied RPC may answer with; empty
	// means NOT_FOUND or PERMISSION_DENIED.
	codes  []connect.Code
	attack isolationAttack
	// coveredBy names a test elsewhere ("package/dir:TestName") that
	// proves the isolation of an RPC this suite cannot reach (a console
	// session or a streaming one). The coverage test checks it exists.
	coveredBy string
}

func denied(attack isolationAttack) isolationEntry {
	return isolationEntry{outcome: outcomeDenied, attack: attack}
}

// deniedWith is denied for an RPC whose documented refusal is another code,
// such as the policy engine's FAILED_PRECONDITION for a sender domain that is
// not the caller's.
func deniedWith(attack isolationAttack, codes ...connect.Code) isolationEntry {
	return isolationEntry{outcome: outcomeDenied, attack: attack, codes: codes}
}

func scoped(attack isolationAttack) isolationEntry {
	return isolationEntry{outcome: outcomeScoped, attack: attack}
}

func refusedKey(attack isolationAttack) isolationEntry {
	return isolationEntry{outcome: outcomeRefusedKey, attack: attack}
}

func coveredBy(test string) isolationEntry { return isolationEntry{coveredBy: test} }

// Reasons shared by the exempt services. Every one is checked by
// TestServiceOnlyRPCsRefuseTenantKeys: a tenant API key is refused on them.
const (
	reasonServiceToken = "platform service RPC behind a service token: tenant keys are refused (TestServiceOnlyRPCsRefuseTenantKeys), " +
		"and the organization is an input the platform vouches for"
	reasonConsole = "console-only RPC behind the console service token: tenant keys are refused (TestServiceOnlyRPCsRefuseTenantKeys); " +
		"it acts for a signed-in user and organization access is a membership check"
)

// serviceExemption is why a whole service needs no per-RPC case.
type serviceExemption struct {
	reason string
	// test, when set, is the cross-tenant test of the service's org-scoped
	// RPCs ("dir:TestName"); the coverage test checks it exists.
	test string
}

// exemptServices exempts every RPC of a service whose handlers sit behind a
// service token. A new RPC of such a service needs no entry, because it
// cannot be reached with a tenant key, and the refusal test covers it too.
var exemptServices = map[string]serviceExemption{
	"concord.core.v1.AdminService":          {reason: reasonServiceToken + ": staff suspend, resume and restore"},
	"concord.core.v1.DeliveryService":       {reason: reasonServiceToken + ": the worker delivering one queued message"},
	"concord.core.v1.DeliveryEventService":  {reason: reasonServiceToken + ": the worker recording delivery results"},
	"concord.core.v1.MailboxRelayService":   {reason: reasonServiceToken + ": the SMTP relay of concord-smtp"},
	"concord.core.v1.FeedbackIngestService": {reason: reasonServiceToken + ": the report mailbox importing DMARC and TLS reports"},
	"concord.core.v1.InboxSyncService":      {reason: reasonServiceToken + ": concord-inbox reconciling mailboxes"},
	"concord.core.v1.EdgeService":           {reason: reasonServiceToken + ": public edge routes (unsubscribe, MTA-STS, mail client config); unsubscribe tokens are signed per organization"},
	"concord.core.v1.CertificateService":    {reason: reasonServiceToken + ": the edge obtaining per-domain certificates; the host names its domain, and each decision and key is bound to that domain's organization", test: "internal/core/certificate:TestDecideRefusesEveryCaseThatMustNotIssue"},
	"concord.core.v1.SchedulerService":      {reason: reasonServiceToken + ": concord-scheduler claiming and running due schedules under a fencing epoch; every call names the organization of the schedule", test: "internal/core/schedule:TestExecuteNeedsTheOrganizationOfTheSchedule"},
	"concord.core.v1.IdentityService":       {reason: reasonConsole + " (sign-in, sessions, members and invitations)", test: "internal/core/rpc:TestCrossTenantConsoleOrgAccess"},
	"concord.core.v1.OAuthService":          {reason: reasonConsole + " (grants belong to a user)", test: "internal/core/oauth:TestCrossTenantIsolation"},
	"concord.core.v1.OrganizationService":   {reason: reasonConsole + " (get, update, delete)", test: "internal/core/rpc:TestCrossTenantConsoleOrgAccess"},
}

func procedure(service, method string) string { return "/" + service + "/" + method }

// isolationRegistry maps every tenant-facing RPC procedure to its case.
func isolationRegistry() map[string]isolationEntry {
	registry := map[string]isolationEntry{}
	for _, add := range []func(map[string]isolationEntry){
		addCredentialCases, addDomainCases, addSuppressionCases, addWebhookCases, addTemplateCases,
		addAccountCases, addDNSProviderCases, addMessageCases, addInboxCases, addContactCases, addScheduleCases, addCampaignCases, addSettingsCases, addCreditCases,
		addAuditCases, addPrivacyCases,
	} {
		add(registry)
	}
	return registry
}

func addCredentialCases(registry map[string]isolationEntry) {
	registry[corev1connect.CredentialServiceAuthenticateProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.credentials.Authenticate, &corev1.AuthenticateRequest{})
	})
	registry[corev1connect.CredentialServiceAuthenticateMailboxProcedure] = refusedKey(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.credentials.AuthenticateMailbox, &corev1.AuthenticateMailboxRequest{})
	})
	registry[corev1connect.MailScanServiceScanMessageProcedure] = coveredBy("internal/core/rpc:TestMailScanSurfacesAPermissionDenial")
	registry[corev1connect.CredentialServiceCreateCredentialProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.credentials.CreateCredential, &corev1.CreateCredentialRequest{
			Name: "x", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Scopes: []string{"send:tx"}, DomainId: victim.domainID,
		})
	})
	registry[corev1connect.CredentialServiceListCredentialsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.credentials.ListCredentials, &corev1.ListCredentialsRequest{IncludeRevoked: true})
	})
	registry[corev1connect.CredentialServiceRevokeCredentialProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.credentials.RevokeCredential, &corev1.RevokeCredentialRequest{CredentialId: victim.credentialID})
	})
}

func addDomainCases(registry map[string]isolationEntry) {
	domainCase := func(call func(ctx context.Context, s *isolationStack, caller isolationOrg, domainID string) (proto.Message, error)) isolationEntry {
		return denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
			return call(ctx, s, caller, victim.domainID)
		})
	}
	registry[corev1connect.DomainServiceCreateDomainProcedure] = deniedWith(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.domains.CreateDomain, &corev1.CreateDomainRequest{Name: victim.domainName})
	}, connect.CodeFailedPrecondition)
	// Opening a dispute of the victim's name succeeds the same way as for any
	// name: it answers with the caller's own dispute and token, and reveals
	// nothing of the victim's domain. The answer carries the name the caller
	// sent, so the message checked for the victim's data is the answer without
	// it.
	registry[corev1connect.DomainServiceOpenDomainDisputeProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		res, err := s.domains.OpenDomainDispute(ctx, identAuthed(caller.key, &corev1.OpenDomainDisputeRequest{Name: victim.domainName, Contact: "dns admin of " + caller.label}))
		if err != nil {
			return nil, err
		}
		assert.Equal(s.t, victim.domainName, res.Msg.GetDispute().GetName())
		return &corev1.OpenDomainDisputeResponse{
			Dispute: &corev1.DomainDispute{Id: res.Msg.GetDispute().GetId(), Status: res.Msg.GetDispute().GetStatus()},
			Record:  &corev1.DNSRecord{Value: res.Msg.GetRecord().GetValue()},
		}, nil
	})
	registry[corev1connect.DomainServiceGetDomainProcedure] = domainCase(func(ctx context.Context, s *isolationStack, caller isolationOrg, id string) (proto.Message, error) {
		return invoke(ctx, caller.key, s.domains.GetDomain, &corev1.GetDomainRequest{DomainId: id})
	})
	registry[corev1connect.DomainServiceListDomainsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.domains.ListDomains, &corev1.ListDomainsRequest{})
	})
	registry[corev1connect.DomainServiceUpdateDomainProcedure] = domainCase(func(ctx context.Context, s *isolationStack, caller isolationOrg, id string) (proto.Message, error) {
		paused := true
		return invoke(ctx, caller.key, s.domains.UpdateDomain, &corev1.UpdateDomainRequest{DomainId: id, Paused: &paused})
	})
	registry[corev1connect.DomainServiceDeleteDomainProcedure] = domainCase(func(ctx context.Context, s *isolationStack, caller isolationOrg, id string) (proto.Message, error) {
		return invoke(ctx, caller.key, s.domains.DeleteDomain, &corev1.DeleteDomainRequest{DomainId: id})
	})
	registry[corev1connect.DomainServiceGetDNSPlanProcedure] = domainCase(func(ctx context.Context, s *isolationStack, caller isolationOrg, id string) (proto.Message, error) {
		return invoke(ctx, caller.key, s.domains.GetDNSPlan, &corev1.GetDNSPlanRequest{DomainId: id})
	})
	registry[corev1connect.DomainServiceVerifyDomainProcedure] = domainCase(func(ctx context.Context, s *isolationStack, caller isolationOrg, id string) (proto.Message, error) {
		return invoke(ctx, caller.key, s.domains.VerifyDomain, &corev1.VerifyDomainRequest{DomainId: id})
	})
	registry[corev1connect.DomainServiceRotateDKIMProcedure] = domainCase(func(ctx context.Context, s *isolationStack, caller isolationOrg, id string) (proto.Message, error) {
		return invoke(ctx, caller.key, s.domains.RotateDKIM, &corev1.RotateDKIMRequest{DomainId: id})
	})
}

func addSuppressionCases(registry map[string]isolationEntry) {
	registry[corev1connect.SuppressionServiceCheckSuppressionProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.suppressions.CheckSuppression, &corev1.CheckSuppressionRequest{Email: victim.email})
	})
	registry[corev1connect.SuppressionServiceListSuppressionsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.suppressions.ListSuppressions, &corev1.ListSuppressionsRequest{})
	})
	registry[corev1connect.SuppressionServiceAddSuppressionProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		// An organization suppresses addresses of its own list; the new row
		// is the caller's, and the victim's list stays as it was.
		return invoke(ctx, caller.key, s.suppressions.AddSuppression, &corev1.AddSuppressionRequest{Email: "new-" + strings.ToLower(caller.label) + "@example.org"})
	})
	registry[corev1connect.SuppressionServiceRemoveSuppressionProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.suppressions.RemoveSuppression, &corev1.RemoveSuppressionRequest{Email: victim.email})
	})
}

// addContactCases covers ContactService: lists, upserts and imports act on
// the caller's own book; every call naming the other organization's contact,
// audience or import job is NOT_FOUND.
func addContactCases(registry map[string]isolationEntry) {
	registry[corev1connect.ContactServiceUpsertContactProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		// A contact is created in the caller's own book; the victim's book
		// stays as it was.
		return invoke(ctx, caller.key, s.contacts.UpsertContact, &corev1.UpsertContactRequest{
			Email: "new-" + strings.ToLower(caller.label) + "@leads.example", Provenance: corev1.ConsentProvenance_CONSENT_PROVENANCE_KNOWN,
			Consent: &corev1.Consent{Source: "signup_form", Time: timestamppb.New(identEpoch.Add(-time.Hour))}, IdempotencyKey: attackKey(caller, "upsert-contact"),
		})
	})
	registry[corev1connect.ContactServiceGetContactProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.GetContact, &corev1.GetContactRequest{ContactId: victim.contactID})
	})
	registry[corev1connect.ContactServiceListContactsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.ListContacts, &corev1.ListContactsRequest{})
	})
	registry[corev1connect.ContactServiceDeleteContactProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.DeleteContact, &corev1.DeleteContactRequest{ContactId: victim.contactID})
	})
	registry[corev1connect.ContactServiceIssueConfirmationTokenProcedure] = deniedWith(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.IssueConfirmationToken, &corev1.IssueConfirmationTokenRequest{ContactId: victim.contactID})
	}, connect.CodeNotFound, connect.CodeUnavailable)
	registry[corev1connect.ContactServiceRequestConfirmationProcedure] = deniedWith(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.RequestConfirmation, &corev1.RequestConfirmationRequest{
			ContactId: victim.contactID, From: "news@" + strings.ToLower(caller.label) + ".example", IdempotencyKey: attackKey(caller, "request-confirmation"),
		})
	}, connect.CodeNotFound, connect.CodeUnavailable)
	registry[corev1connect.ContactServiceExportContactProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.ExportContact, &corev1.ExportContactRequest{ContactId: victim.contactID})
	})
	registry[corev1connect.ContactServiceEraseContactProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.EraseContact, &corev1.EraseContactRequest{ContactId: victim.contactID, IdempotencyKey: attackKey(caller, "erase-contact")})
	})
	registry[corev1connect.ContactServiceImportContactsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.ImportContacts, &corev1.ImportContactsRequest{
			Csv: []byte("email,consent_source,consent_at\nnew@leads.example,import,2026-11-01\n"), IdempotencyKey: attackKey(caller, "import"),
		})
	})
	registry[corev1connect.ContactServiceGetImportJobProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.GetImportJob, &corev1.GetImportJobRequest{ImportId: victim.importID})
	})
	registry[corev1connect.ContactServiceUpsertAudienceProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.UpsertAudience, &corev1.UpsertAudienceRequest{
			AudienceId: victim.audienceID, Name: "taken-over", Kind: corev1.AudienceKind_AUDIENCE_KIND_STATIC,
		})
	})
	registry[corev1connect.ContactServiceGetAudienceProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.GetAudience, &corev1.GetAudienceRequest{AudienceId: victim.audienceID})
	})
	registry[corev1connect.ContactServiceListAudiencesProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.ListAudiences, &corev1.ListAudiencesRequest{})
	})
	registry[corev1connect.ContactServiceDeleteAudienceProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.DeleteAudience, &corev1.DeleteAudienceRequest{AudienceId: victim.audienceID})
	})
	registry[corev1connect.ContactServiceAddAudienceMembersProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.AddAudienceMembers, &corev1.AddAudienceMembersRequest{AudienceId: victim.audienceID, ContactIds: []string{victim.contactID}})
	})
	registry[corev1connect.ContactServiceRemoveAudienceMembersProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.RemoveAudienceMembers, &corev1.RemoveAudienceMembersRequest{AudienceId: victim.audienceID, ContactIds: []string{victim.contactID}})
	})
	registry[corev1connect.ContactServicePreviewSegmentProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.contacts.PreviewSegment, &corev1.PreviewSegmentRequest{AudienceId: victim.audienceID})
	})
}

func addTemplateCases(registry map[string]isolationEntry) {
	registry[corev1connect.TemplateServiceUpsertTemplateProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.templates.UpsertTemplate, &corev1.UpsertTemplateRequest{
			Slug: "new-" + strings.ToLower(caller.label), Name: "Copy", Subject: "Hi", Html: "<p>Hi</p>", IdempotencyKey: attackKey(caller, "upsert-template"),
		})
	})
	registry[corev1connect.TemplateServiceGetTemplateProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.templates.GetTemplate, &corev1.GetTemplateRequest{TemplateId: victim.templateID})
	})
	registry[corev1connect.TemplateServiceListTemplatesProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.templates.ListTemplates, &corev1.ListTemplatesRequest{})
	})
	registry[corev1connect.TemplateServiceListTemplateVersionsProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.templates.ListTemplateVersions, &corev1.ListTemplateVersionsRequest{TemplateId: victim.templateID})
	})
	registry[corev1connect.TemplateServicePreviewTemplateProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.templates.PreviewTemplate, &corev1.PreviewTemplateRequest{TemplateId: victim.templateID})
	})
	registry[corev1connect.TemplateServiceValidateTemplateProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.templates.ValidateTemplate, &corev1.ValidateTemplateRequest{Subject: "Hi", Html: "<p>Hi</p>"})
	})
	registry[corev1connect.TemplateServicePublishVersionProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.templates.PublishVersion, &corev1.PublishVersionRequest{
			TemplateId: victim.templateID, Version: 1, IdempotencyKey: attackKey(caller, "publish-template"),
		})
	})
	registry[corev1connect.TemplateServiceDeleteTemplateProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.templates.DeleteTemplate, &corev1.DeleteTemplateRequest{
			TemplateId: victim.templateID, IdempotencyKey: attackKey(caller, "delete-template"),
		})
	})
}

func addWebhookCases(registry map[string]isolationEntry) {
	registry[corev1connect.WebhookServiceCreateWebhookEndpointProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.webhooks.CreateWebhookEndpoint, &corev1.CreateWebhookEndpointRequest{
			Url: "https://hooks.acme.example/new-" + caller.label, Events: []string{"email.delivered"}, IdempotencyKey: attackKey(caller, "create-webhook"),
		})
	})
	registry[corev1connect.WebhookServiceListWebhookEndpointsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.webhooks.ListWebhookEndpoints, &corev1.ListWebhookEndpointsRequest{})
	})
	registry[corev1connect.WebhookServiceDeleteWebhookEndpointProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.webhooks.DeleteWebhookEndpoint, &corev1.DeleteWebhookEndpointRequest{EndpointId: victim.endpointID})
	})
	registry[corev1connect.WebhookServiceListWebhookDeliveriesProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.webhooks.ListWebhookDeliveries, &corev1.ListWebhookDeliveriesRequest{EndpointId: victim.endpointID})
	})
	registry[corev1connect.WebhookServiceReplayWebhookDeliveryProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.webhooks.ReplayWebhookDelivery, &corev1.ReplayWebhookDeliveryRequest{
			DeliveryId: victim.deliveryID, IdempotencyKey: attackKey(caller, "redeliver-webhook"),
		})
	})
}

// addAccountCases covers the audit, usage and reputation services, which
// answer for the caller's organization only.
func addAccountCases(registry map[string]isolationEntry) {
	registry[corev1connect.AuditServiceRecordEventProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.audit.RecordEvent, &corev1.RecordEventRequest{Action: "attack.call"})
	})
	registry[corev1connect.UsageServiceGetUsageProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.usage.GetUsage, &corev1.GetUsageRequest{})
	})
	registry[corev1connect.UsageServiceGetPlanLimitsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.usage.GetPlanLimits, &corev1.GetPlanLimitsRequest{})
	})
	registry[corev1connect.BillingServiceCreateCheckoutSessionProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.billing.CreateCheckoutSession, &corev1.CreateCheckoutSessionRequest{Plan: "starter"})
	})
	registry[corev1connect.BillingServiceCreatePortalSessionProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.billing.CreatePortalSession, &corev1.CreatePortalSessionRequest{})
	})
	registry[corev1connect.ReputationServiceGetReputationProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.reputation.GetReputation, &corev1.GetReputationRequest{})
	})
	registry[corev1connect.FeedbackServiceGetDMARCSummaryProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.feedback.GetDMARCSummary, &corev1.GetDMARCSummaryRequest{DomainId: victim.domainID})
	})
	registry[corev1connect.FeedbackServiceGetTLSReportSummaryProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.feedback.GetTLSReportSummary, &corev1.GetTLSReportSummaryRequest{DomainId: victim.domainID})
	})
}

func addDNSProviderCases(registry map[string]isolationEntry) {
	registry[corev1connect.DNSProviderServiceListDNSProvidersProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.dnsProviders.ListDNSProviders, &corev1.ListDNSProvidersRequest{})
	})
	registry[corev1connect.DNSProviderServiceListDNSProviderConnectionsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.dnsProviders.ListDNSProviderConnections, &corev1.ListDNSProviderConnectionsRequest{})
	})
	registry[corev1connect.DNSProviderServiceConnectDNSProviderProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.dnsProviders.ConnectDNSProvider, &corev1.ConnectDNSProviderRequest{
			DomainId: victim.domainID, Provider: "memory", Credentials: map[string]string{"api_token": dnsCanary}, IdempotencyKey: attackKey(caller, "connect-dns-provider"),
		})
	})
	registry[corev1connect.DNSProviderServiceGetDNSProviderConnectionProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.dnsProviders.GetDNSProviderConnection, &corev1.GetDNSProviderConnectionRequest{DomainId: victim.domainID})
	})
	registry[corev1connect.DNSProviderServiceDeleteDNSProviderConnectionProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.dnsProviders.DeleteDNSProviderConnection, &corev1.DeleteDNSProviderConnectionRequest{DomainId: victim.domainID, IdempotencyKey: attackKey(caller, "delete-dns-provider")})
	})
	registry[corev1connect.DNSProviderServiceApplyDNSPlanProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.dnsProviders.ApplyDNSPlan, &corev1.ApplyDNSPlanRequest{DomainId: victim.domainID, IdempotencyKey: attackKey(caller, "apply-dns-plan")})
	})
}

func addMessageCases(registry map[string]isolationEntry) {
	registry[corev1connect.MessageServiceGetMessageProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.realMessages.GetMessage, &corev1.GetMessageRequest{MessageId: victim.messageID})
	})
	registry[corev1connect.MessageServiceListMessageEventsProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.realMessages.ListMessageEvents, &corev1.ListMessageEventsRequest{MessageId: victim.messageID})
	})
	// Sending from another organization's domain is refused by the policy
	// engine's alignment gate with a documented reason.
	registry[corev1connect.MessageServiceSendMessageProcedure] = deniedWith(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.realMessages.SendMessage, &corev1.SendMessageRequest{
			From: "ceo@" + victim.domainName, To: []string{"ana@example.org"}, Subject: "x", Text: "x", IdempotencyKey: attackKey(caller, "send-message"),
		})
	}, connect.CodeFailedPrecondition)
	registry[corev1connect.MessageServiceLintMessageProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.realMessages.LintMessage, &corev1.LintMessageRequest{
			From: "ceo@" + victim.domainName, To: []string{"ana@example.org"}, Subject: "x", Text: "x",
		})
	})
	registry[corev1connect.MessageServiceSubmitMessageProcedure] = deniedWith(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		stream := s.realMessages.SubmitMessage(ctx)
		stream.RequestHeader().Set("Authorization", "Bearer "+caller.key)
		frames := []*corev1.SubmitMessageRequest{
			{Frame: &corev1.SubmitMessageRequest_Envelope{Envelope: &corev1.SubmitEnvelope{
				MailFrom: "ceo@" + victim.domainName, RcptTo: []string{"ana@example.org"}, IdempotencyKey: attackKey(caller, "submit-message"),
			}}},
			{Frame: &corev1.SubmitMessageRequest_Chunk{Chunk: []byte("From: ceo@" + victim.domainName + "\r\nSubject: x\r\n\r\nx\r\n")}},
		}
		for _, frame := range frames {
			if err := stream.Send(frame); err != nil {
				break
			}
		}
		res, err := stream.CloseAndReceive()
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}, connect.CodeFailedPrecondition)
}

func addInboxCases(registry map[string]isolationEntry) {
	inbox := func(rpcName string, call func(ctx context.Context, s *isolationStack, caller string, v isolationOrg) (proto.Message, error)) {
		registry[procedure("concord.core.v1.InboxService", rpcName)] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
			return call(ctx, s, caller.key, victim)
		})
	}
	inbox("GetInboundSettings", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.GetInboundSettings, &corev1.GetInboundSettingsRequest{DomainId: v.domainID})
	})
	inbox("UpdateInboundSettings", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.UpdateInboundSettings, &corev1.UpdateInboundSettingsRequest{DomainId: v.domainID, Enabled: false})
	})
	inbox("CreateMailbox", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.CreateMailbox, &corev1.CreateMailboxRequest{DomainId: v.domainID, LocalPart: "mallory", IdempotencyKey: "attack"})
	})
	inbox("ListMailboxes", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.ListMailboxes, &corev1.ListMailboxesRequest{DomainId: v.domainID})
	})
	inbox("GetMailbox", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.GetMailbox, &corev1.GetMailboxRequest{DomainId: v.domainID, MailboxId: v.mailboxID})
	})
	inbox("UpdateMailbox", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.UpdateMailbox, &corev1.UpdateMailboxRequest{DomainId: v.domainID, MailboxId: v.mailboxID, Active: proto.Bool(false)})
	})
	inbox("DeleteMailbox", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.DeleteMailbox, &corev1.DeleteMailboxRequest{DomainId: v.domainID, MailboxId: v.mailboxID})
	})
	inbox("CreateAlias", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.CreateAlias, &corev1.CreateAliasRequest{DomainId: v.domainID, LocalPart: "evil", Targets: []string{"ana@" + v.domainName}})
	})
	inbox("ListAliases", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.ListAliases, &corev1.ListAliasesRequest{DomainId: v.domainID})
	})
	inbox("DeleteAlias", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.DeleteAlias, &corev1.DeleteAliasRequest{DomainId: v.domainID, AliasId: v.aliasID})
	})
	inbox("CreateInboundRoute", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.CreateInboundRoute, &corev1.CreateInboundRouteRequest{
			DomainId: v.domainID, MatchPattern: "evil+*", WebhookUrl: "https://hooks.acme.example/evil",
		})
	})
	inbox("GetInboundRoute", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.GetInboundRoute, &corev1.GetInboundRouteRequest{DomainId: v.domainID, RouteId: v.routeID})
	})
	inbox("ListInboundRoutes", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.ListInboundRoutes, &corev1.ListInboundRoutesRequest{DomainId: v.domainID})
	})
	inbox("DeleteInboundRoute", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.DeleteInboundRoute, &corev1.DeleteInboundRouteRequest{DomainId: v.domainID, RouteId: v.routeID})
	})
	inbox("CreateAppPassword", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.CreateAppPassword, &corev1.CreateAppPasswordRequest{DomainId: v.domainID, MailboxId: v.mailboxID, Label: "evil"})
	})
	inbox("ListAppPasswords", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.ListAppPasswords, &corev1.ListAppPasswordsRequest{DomainId: v.domainID, MailboxId: v.mailboxID})
	})
	inbox("RevokeAppPassword", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.RevokeAppPassword, &corev1.RevokeAppPasswordRequest{DomainId: v.domainID, MailboxId: v.mailboxID, AppPasswordId: v.appPassword})
	})
	inbox("PutMailboxShare", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.PutMailboxShare, &corev1.PutMailboxShareRequest{
			DomainId: v.domainID, MailboxId: v.mailboxID, GranteeMailboxId: v.granteeID, Rights: corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ_WRITE,
		})
	})
	inbox("ListMailboxShares", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.ListMailboxShares, &corev1.ListMailboxSharesRequest{DomainId: v.domainID, MailboxId: v.mailboxID})
	})
	inbox("DeleteMailboxShare", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.DeleteMailboxShare, &corev1.DeleteMailboxShareRequest{DomainId: v.domainID, MailboxId: v.mailboxID, GranteeMailboxId: v.granteeID})
	})
	inbox("CreateMailboxDataRequest", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.CreateMailboxDataRequest, &corev1.CreateMailboxDataRequestRequest{
			DomainId: v.domainID, MailboxId: v.mailboxID, Kind: corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_ERASE,
		})
	})
	inbox("GetMailboxDataRequest", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.GetMailboxDataRequest, &corev1.GetMailboxDataRequestRequest{DomainId: v.domainID, MailboxId: v.mailboxID, RequestId: v.dataRequest})
	})
	inbox("ListMailboxDataRequests", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.inbox.ListMailboxDataRequests, &corev1.ListMailboxDataRequestsRequest{DomainId: v.domainID, MailboxId: v.mailboxID})
	})
	registry[corev1connect.InboxServiceSearchMailProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.inbox.SearchMail, &corev1.SearchMailRequest{Query: victim.domainName})
	})
}

// attackKey is the idempotency key of one attack by caller. Every attack has
// its own: the core scopes keys per organization, so two attacks of one
// caller sharing a key with different requests would answer each other
// ABORTED, in whichever order the registry map is walked.
func attackKey(caller isolationOrg, attack string) string {
	return "attack-" + caller.label + "-" + attack
}

func addScheduleCases(registry map[string]isolationEntry) {
	schedule := func(rpcName string, call func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error)) {
		registry[procedure("concord.core.v1.ScheduleService", rpcName)] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
			return call(ctx, s, caller.key, victim)
		})
	}
	schedule("GetSchedule", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.schedules.GetSchedule, &corev1.GetScheduleRequest{Id: v.scheduleID})
	})
	schedule("PauseSchedule", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.schedules.PauseSchedule, &corev1.PauseScheduleRequest{Id: v.scheduleID})
	})
	schedule("ResumeSchedule", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.schedules.ResumeSchedule, &corev1.ResumeScheduleRequest{Id: v.scheduleID})
	})
	schedule("CancelSchedule", func(ctx context.Context, s *isolationStack, key string, v isolationOrg) (proto.Message, error) {
		return invoke(ctx, key, s.schedules.CancelSchedule, &corev1.CancelScheduleRequest{Id: v.scheduleID})
	})
	// The caller schedules from its own domain with the victim's template
	// slug; the sender-domain attack is the REST case of POST /v1/schedules.
	registry[corev1connect.ScheduleServiceCreateScheduleProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.schedules.CreateSchedule, &corev1.CreateScheduleRequest{
			DomainId: caller.domainID, Kind: corev1.ScheduleKind_SCHEDULE_KIND_ONE_OFF, RunTime: timestamppb.New(identEpoch.Add(time.Hour)),
			Payload: &corev1.SchedulePayload{
				From: "x@" + caller.domainName, Recipients: []*corev1.ScheduleRecipient{{Email: "a@example.org"}}, TemplateSlug: victim.templateSlug,
			},
			IdempotencyKey: attackKey(caller, "create-schedule"),
		})
	})
	registry[corev1connect.ScheduleServiceListSchedulesProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.schedules.ListSchedules, &corev1.ListSchedulesRequest{})
	})
}

func addCampaignCases(registry map[string]isolationEntry) {
	registry[corev1connect.CampaignServiceCreateCampaignProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		// The victim's domain, audience and template are not the caller's.
		return invoke(ctx, caller.key, s.campaigns.CreateCampaign, &corev1.CreateCampaignRequest{
			Name: "Mine", DomainId: victim.domainID, AudienceId: victim.audienceID, TemplateSlug: victim.promoSlug,
			From: "news@" + victim.domainName, IdempotencyKey: attackKey(caller, "create-campaign"),
		})
	})
	registry[corev1connect.CampaignServiceGetCampaignProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.campaigns.GetCampaign, &corev1.GetCampaignRequest{Id: victim.campaignID})
	})
	registry[corev1connect.CampaignServiceListCampaignsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.campaigns.ListCampaigns, &corev1.ListCampaignsRequest{})
	})
	registry[corev1connect.CampaignServiceUpdateCampaignProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.campaigns.UpdateCampaign, &corev1.UpdateCampaignRequest{Id: victim.campaignID, Name: "Hijacked"})
	})
	registry[corev1connect.CampaignServiceScheduleCampaignProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.campaigns.ScheduleCampaign, &corev1.ScheduleCampaignRequest{Id: victim.campaignID})
	})
	registry[corev1connect.CampaignServicePauseCampaignProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.campaigns.PauseCampaign, &corev1.PauseCampaignRequest{Id: victim.campaignID})
	})
	registry[corev1connect.CampaignServiceResumeCampaignProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.campaigns.ResumeCampaign, &corev1.ResumeCampaignRequest{Id: victim.campaignID})
	})
	registry[corev1connect.CampaignServiceCancelCampaignProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.campaigns.CancelCampaign, &corev1.CancelCampaignRequest{Id: victim.campaignID})
	})
}

// Settings RPCs take no resource ID: every call reads or writes the caller's
// own organization, so each case is scoped and the victim's quota must not
// show in the response.
func addSettingsCases(registry map[string]isolationEntry) {
	registry[corev1connect.SettingsServiceListSettingsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.settings.ListSettings, &corev1.ListSettingsRequest{})
	})
	registry[corev1connect.SettingsServiceGetSettingProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.settings.GetSetting, &corev1.GetSettingRequest{Key: "sending.daily_quota"})
	})
	registry[corev1connect.SettingsServiceUpdateSettingProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.settings.UpdateSetting, &corev1.UpdateSettingRequest{Key: "sending.daily_quota", Value: structpb.NewNumberValue(caller.quota())})
	})
	registry[corev1connect.SettingsServiceResetSettingProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.settings.ResetSetting, &corev1.ResetSettingRequest{Key: "sending.mcp_hourly_budget"})
	})
}

// Credit RPCs take no organization: every call reads or buys for the caller's
// own ledger, so each case is scoped and the victim's gift (its entry ID,
// reason and amount) must not show in the response. The staff RPCs of
// AdminService name an organization and sit behind the admin service token;
// TestCreditStaffRPCsActOnTheNamedOrganizationOnly proves them.
func addCreditCases(registry map[string]isolationEntry) {
	registry[corev1connect.CreditServiceGetCreditsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.credits.GetCredits, &corev1.GetCreditsRequest{})
	})
	registry[corev1connect.CreditServiceListCreditLedgerProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.credits.ListCreditLedger, &corev1.ListCreditLedgerRequest{})
	})
	registry[corev1connect.BillingServiceCreateCreditCheckoutSessionProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.billing.CreateCreditCheckoutSession, &corev1.CreateCreditCheckoutSessionRequest{Amount: 5000})
	})
}

func addAuditCases(registry map[string]isolationEntry) {
	registry[corev1connect.AuditServiceListEventsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.auditLog.ListEvents, &corev1.ListEventsRequest{Page: &corev1.PageRequest{PageSize: 100}})
	})
}

func addPrivacyCases(registry map[string]isolationEntry) {
	registry[corev1connect.PrivacyServiceCreateExportProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.privacyExports.CreateExport, &corev1.CreateExportRequest{Subject: "organization"})
	})
	registry[corev1connect.PrivacyServiceListExportsProcedure] = scoped(func(ctx context.Context, s *isolationStack, caller, _ isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.privacyExports.ListExports, &corev1.ListExportsRequest{})
	})
	registry[corev1connect.PrivacyServiceGetExportProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.privacyExports.GetExport, &corev1.GetExportRequest{ExportId: victim.exportID})
	})
	registry[corev1connect.PrivacyServiceDownloadExportProcedure] = denied(func(ctx context.Context, s *isolationStack, caller, victim isolationOrg) (proto.Message, error) {
		return invoke(ctx, caller.key, s.privacyExports.DownloadExport, &corev1.DownloadExportRequest{ExportId: victim.exportID})
	})
}
