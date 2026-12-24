package workloadid

import "github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"

// Workload names a caller by the Kubernetes service account its pods run as.
// The SPIFFE ID of a workload is spiffe://<trust domain>/ns/<namespace>/sa/<Workload>.
type Workload string

// The workloads that call the Mail Core. The names are the ServiceAccounts
// the charts create (deploy/charts/<chart>, named after the workload) and the
// principals of the Istio AuthorizationPolicy of concord-core
// (deploy/charts/concord-core/values.yaml, authorizationPolicy); a test keeps
// the two lists equal.
const (
	// API is concord-api: the REST API, the console and /v1/tools.
	API Workload = "concord-api"
	// APIEdge is the edge role of concord-api: unsubscribe, MTA-STS, mail
	// client configuration and click and open tracking routes.
	APIEdge Workload = "concord-api-edge"
	// MCP is concord-mcp: the agent tool server.
	MCP Workload = "concord-mcp"
	// SMTP is concord-smtp: submission and the mailbox relay.
	SMTP Workload = "concord-smtp"
	// Worker is concord-worker: deliveries and the KumoMTA log hook.
	Worker Workload = "concord-worker"
	// Inbox is concord-inbox, the MTA hook role.
	Inbox Workload = "concord-inbox"
	// InboxReconciler is the reconciler role of concord-inbox.
	InboxReconciler Workload = "concord-inbox-reconciler"
	// Scheduler is concord-scheduler: it claims due schedules and runs them.
	Scheduler Workload = "concord-scheduler"
	// Operator is the identity of staff running concordctl from outside the
	// cluster (kubectl port-forward). Its token is minted on demand with
	// `kubectl create token`, so it never reaches the core through the mesh
	// and is not an Istio AuthorizationPolicy principal.
	Operator Workload = "concord-operator"
)

// OutsideMesh are the workloads whose calls do not cross the Istio mesh, so
// they are not principals of the core's AuthorizationPolicy.
var OutsideMesh = []Workload{Operator}

// allowList is the one table of who may call what: every ConnectRPC procedure
// of the Mail Core and the workloads allowed to call it. It is derived from
// the call sites of the adapters' core clients (internal/httpapi,
// internal/tools, internal/smtpd, internal/inbox, internal/worker,
// internal/ops/kumoevents, internal/ctl), so an adapter holds a procedure
// only if it calls it. A new RPC has no caller until it is listed here:
// TestEveryProcedureIsListed fails, and enforce mode refuses the call.
//
// This is defense in depth under the per-service tokens and the tenant
// credentials, which still apply to every call that passes.
var allowList = map[string][]Workload{
	// AdminService
	corev1connect.AdminServiceSuspendOrganizationProcedure:          {Operator},
	corev1connect.AdminServiceResumeOrganizationProcedure:           {Operator},
	corev1connect.AdminServiceRestoreOrganizationProcedure:          {Operator},
	corev1connect.AdminServiceSetOrganizationPlanProcedure:          {Operator},
	corev1connect.AdminServiceSetDomainTrackingCertificateProcedure: {Operator},
	corev1connect.AdminServiceGetOrganizationSettingsProcedure:      {Operator},
	corev1connect.AdminServiceSetSettingOverrideProcedure:           {Operator},
	corev1connect.AdminServiceClearSettingOverrideProcedure:         {Operator},
	corev1connect.AdminServiceSetPlatformSettingProcedure:           {Operator},
	corev1connect.AdminServiceListDomainDisputesProcedure:           {Operator},
	corev1connect.AdminServiceGetDomainDisputeProcedure:             {Operator},
	corev1connect.AdminServiceResolveDomainDisputeProcedure:         {Operator},
	corev1connect.AdminServiceGrantCreditProcedure:                  {Operator},
	corev1connect.AdminServiceReverseCreditEntryProcedure:           {Operator},
	corev1connect.AdminServiceListOrganizationCreditLedgerProcedure: {Operator},
	corev1connect.AdminServiceListAuditEventsProcedure:              {Operator},

	// AuditService
	corev1connect.AuditServiceRecordEventProcedure: {API, MCP},
	corev1connect.AuditServiceListEventsProcedure:  {API, MCP},

	// PrivacyService: no tool exports data, so only the REST API and the
	// console call it.
	corev1connect.PrivacyServiceCreateExportProcedure:   {API},
	corev1connect.PrivacyServiceGetExportProcedure:      {API},
	corev1connect.PrivacyServiceListExportsProcedure:    {API},
	corev1connect.PrivacyServiceDownloadExportProcedure: {API},

	// CertificateService: the edge only. The issuance decision, the
	// encrypted storage and the lease of per-domain TLS certificates.
	corev1connect.CertificateServiceAuthorizeCertificateHostProcedure:    {APIEdge},
	corev1connect.CertificateServiceGetCertificateProcedure:              {APIEdge},
	corev1connect.CertificateServiceBeginCertificateIssuanceProcedure:    {APIEdge},
	corev1connect.CertificateServiceCompleteCertificateIssuanceProcedure: {APIEdge},
	corev1connect.CertificateServiceFailCertificateIssuanceProcedure:     {APIEdge},
	corev1connect.CertificateServiceListCertificateWorkProcedure:         {APIEdge},

	// ContactService
	corev1connect.ContactServiceUpsertContactProcedure:          {API, MCP},
	corev1connect.ContactServiceGetContactProcedure:             {API, MCP},
	corev1connect.ContactServiceListContactsProcedure:           {API, MCP},
	corev1connect.ContactServiceDeleteContactProcedure:          {API},
	corev1connect.ContactServiceIssueConfirmationTokenProcedure: {API},
	corev1connect.ContactServiceRequestConfirmationProcedure:    {API},
	corev1connect.ContactServiceExportContactProcedure:          {API},
	corev1connect.ContactServiceEraseContactProcedure:           {API},
	corev1connect.ContactServiceImportContactsProcedure:         {API},
	corev1connect.ContactServiceGetImportJobProcedure:           {API},
	corev1connect.ContactServiceUpsertAudienceProcedure:         {API},
	corev1connect.ContactServiceGetAudienceProcedure:            {API, MCP},
	corev1connect.ContactServiceListAudiencesProcedure:          {API, MCP},
	corev1connect.ContactServiceDeleteAudienceProcedure:         {API},
	corev1connect.ContactServiceAddAudienceMembersProcedure:     {API},
	corev1connect.ContactServiceRemoveAudienceMembersProcedure:  {API},
	corev1connect.ContactServicePreviewSegmentProcedure:         {API, MCP},

	// CredentialService
	corev1connect.CredentialServiceAuthenticateProcedure:        {API, MCP, SMTP},
	corev1connect.CredentialServiceAuthenticateMailboxProcedure: {API, SMTP},
	corev1connect.CredentialServiceCreateCredentialProcedure:    {API},
	corev1connect.CredentialServiceRevokeCredentialProcedure:    {API},
	corev1connect.CredentialServiceListCredentialsProcedure:     {API},

	// DeliveryService
	corev1connect.DeliveryServiceDeliverMessageProcedure: {Worker},

	// DeliveryEventService
	corev1connect.DeliveryEventServiceRecordDeliveryResultsProcedure: {Worker},

	// DNSProviderService
	corev1connect.DNSProviderServiceListDNSProvidersProcedure:            {API},
	corev1connect.DNSProviderServiceConnectDNSProviderProcedure:          {API},
	corev1connect.DNSProviderServiceGetDNSProviderConnectionProcedure:    {API},
	corev1connect.DNSProviderServiceListDNSProviderConnectionsProcedure:  {API},
	corev1connect.DNSProviderServiceDeleteDNSProviderConnectionProcedure: {API},
	corev1connect.DNSProviderServiceApplyDNSPlanProcedure:                {API, MCP},

	// DomainService
	corev1connect.DomainServiceCreateDomainProcedure: {API},
	corev1connect.DomainServiceGetDomainProcedure:    {API},
	corev1connect.DomainServiceListDomainsProcedure:  {API, MCP},
	corev1connect.DomainServiceGetDNSPlanProcedure:   {API, MCP},
	corev1connect.DomainServiceVerifyDomainProcedure: {API, MCP},
	corev1connect.DomainServiceUpdateDomainProcedure: {API},
	corev1connect.DomainServiceDeleteDomainProcedure: {API},
	corev1connect.DomainServiceRotateDKIMProcedure:   {API, MCP},
	// OpenDomainDispute: the REST API, concordctl (through the API) and the
	// domains.dispute_open tool.
	corev1connect.DomainServiceOpenDomainDisputeProcedure: {API, MCP},

	// EdgeService
	corev1connect.EdgeServiceCheckUnsubscribeTokenProcedure: {APIEdge},
	corev1connect.EdgeServiceUnsubscribeProcedure:           {APIEdge},
	corev1connect.EdgeServiceConfirmContactProcedure:        {APIEdge},
	corev1connect.EdgeServiceGetMTASTSPolicyProcedure:       {APIEdge},
	corev1connect.EdgeServiceGetMailClientConfigProcedure:   {APIEdge},
	corev1connect.EdgeServiceRecordClickProcedure:           {APIEdge},
	corev1connect.EdgeServiceRecordOpenProcedure:            {APIEdge},

	// FeedbackService
	corev1connect.FeedbackServiceGetDMARCSummaryProcedure:     {API, MCP},
	corev1connect.FeedbackServiceGetTLSReportSummaryProcedure: {API, MCP},

	// FeedbackIngestService
	corev1connect.FeedbackIngestServiceIngestReportProcedure: {Inbox, InboxReconciler, Operator},

	// IdentityService
	corev1connect.IdentityServiceSignUpProcedure:                    {API},
	corev1connect.IdentityServiceResendVerificationProcedure:        {API},
	corev1connect.IdentityServiceVerifyEmailProcedure:               {API},
	corev1connect.IdentityServiceLoginProcedure:                     {API},
	corev1connect.IdentityServiceLoginMFAProcedure:                  {API},
	corev1connect.IdentityServiceGetSessionProcedure:                {API},
	corev1connect.IdentityServiceLogoutProcedure:                    {API},
	corev1connect.IdentityServiceListSessionsProcedure:              {API},
	corev1connect.IdentityServiceRevokeSessionProcedure:             {API},
	corev1connect.IdentityServiceChangePasswordProcedure:            {API},
	corev1connect.IdentityServiceRequestPasswordResetProcedure:      {API},
	corev1connect.IdentityServiceCompletePasswordResetProcedure:     {API},
	corev1connect.IdentityServiceEnrollTOTPProcedure:                {API},
	corev1connect.IdentityServiceConfirmTOTPProcedure:               {API},
	corev1connect.IdentityServiceDisableTOTPProcedure:               {API},
	corev1connect.IdentityServiceBeginPasskeyRegistrationProcedure:  {API},
	corev1connect.IdentityServiceFinishPasskeyRegistrationProcedure: {API},
	corev1connect.IdentityServiceBeginPasskeyLoginProcedure:         {API},
	corev1connect.IdentityServiceFinishPasskeyLoginProcedure:        {API},
	corev1connect.IdentityServiceListPasskeysProcedure:              {API},
	corev1connect.IdentityServiceDeletePasskeyProcedure:             {API},
	corev1connect.IdentityServiceCreateOrganizationProcedure:        {API},
	corev1connect.IdentityServiceListMembershipsProcedure:           {API},
	corev1connect.IdentityServiceListMembersProcedure:               {API},
	corev1connect.IdentityServiceUpdateMemberRoleProcedure:          {API},
	corev1connect.IdentityServiceRemoveMemberProcedure:              {API},
	corev1connect.IdentityServiceCreateInvitationProcedure:          {API},
	corev1connect.IdentityServiceListInvitationsProcedure:           {API},
	corev1connect.IdentityServiceRevokeInvitationProcedure:          {API},
	corev1connect.IdentityServiceAcceptInvitationProcedure:          {API},
	corev1connect.IdentityServiceEraseAccountProcedure:              {API},

	// InboxService
	corev1connect.InboxServiceGetInboundSettingsProcedure:       {API},
	corev1connect.InboxServiceUpdateInboundSettingsProcedure:    {API},
	corev1connect.InboxServiceCreateMailboxProcedure:            {API, MCP},
	corev1connect.InboxServiceGetMailboxProcedure:               {API},
	corev1connect.InboxServiceListMailboxesProcedure:            {API, MCP},
	corev1connect.InboxServiceUpdateMailboxProcedure:            {API},
	corev1connect.InboxServiceDeleteMailboxProcedure:            {API},
	corev1connect.InboxServiceCreateAliasProcedure:              {API, MCP},
	corev1connect.InboxServiceListAliasesProcedure:              {API, MCP},
	corev1connect.InboxServiceDeleteAliasProcedure:              {API},
	corev1connect.InboxServiceCreateInboundRouteProcedure:       {API},
	corev1connect.InboxServiceGetInboundRouteProcedure:          {API},
	corev1connect.InboxServiceListInboundRoutesProcedure:        {API, MCP},
	corev1connect.InboxServiceDeleteInboundRouteProcedure:       {API},
	corev1connect.InboxServiceSearchMailProcedure:               {API, MCP},
	corev1connect.InboxServiceCreateAppPasswordProcedure:        {API},
	corev1connect.InboxServiceListAppPasswordsProcedure:         {API},
	corev1connect.InboxServiceRevokeAppPasswordProcedure:        {API},
	corev1connect.InboxServicePutMailboxShareProcedure:          {API},
	corev1connect.InboxServiceDeleteMailboxShareProcedure:       {API},
	corev1connect.InboxServiceListMailboxSharesProcedure:        {API},
	corev1connect.InboxServiceCreateMailboxDataRequestProcedure: {API},
	corev1connect.InboxServiceGetMailboxDataRequestProcedure:    {API},
	corev1connect.InboxServiceListMailboxDataRequestsProcedure:  {API},

	// InboxSyncService
	corev1connect.InboxSyncServiceListInboundDomainsProcedure:          {Inbox, InboxReconciler},
	corev1connect.InboxSyncServiceListDomainMailboxesProcedure:         {Inbox, InboxReconciler},
	corev1connect.InboxSyncServiceListDomainAliasesProcedure:           {Inbox, InboxReconciler},
	corev1connect.InboxSyncServiceReportMailboxStatusProcedure:         {Inbox, InboxReconciler},
	corev1connect.InboxSyncServiceResolveRecipientProcedure:            {Inbox, InboxReconciler},
	corev1connect.InboxSyncServiceListDomainMailboxDataWorkProcedure:   {Inbox, InboxReconciler},
	corev1connect.InboxSyncServiceCompleteMailboxDataRequestProcedure:  {Inbox, InboxReconciler},
	corev1connect.InboxSyncServiceListPurgedOrganizationsProcedure:     {Inbox, InboxReconciler},
	corev1connect.InboxSyncServiceCompleteOrganizationCleanupProcedure: {Inbox, InboxReconciler},

	// MessageService
	corev1connect.MessageServiceSendMessageProcedure:       {API, MCP},
	corev1connect.MessageServiceSubmitMessageProcedure:     {SMTP},
	corev1connect.MessageServiceGetMessageProcedure:        {API, MCP},
	corev1connect.MessageServiceListMessageEventsProcedure: {API, MCP},
	corev1connect.MessageServiceLintMessageProcedure:       {API, MCP},

	// OAuthService
	corev1connect.OAuthServiceRegisterClientProcedure:     {API},
	corev1connect.OAuthServiceStartAuthorizationProcedure: {API},
	corev1connect.OAuthServiceAuthorizeProcedure:          {API},
	corev1connect.OAuthServiceExchangeTokenProcedure:      {API},
	corev1connect.OAuthServiceRevokeTokenProcedure:        {API},
	corev1connect.OAuthServiceListGrantsProcedure:         {API},
	corev1connect.OAuthServiceRevokeGrantProcedure:        {API},

	// OrganizationService
	corev1connect.OrganizationServiceGetOrganizationProcedure:    {API},
	corev1connect.OrganizationServiceUpdateOrganizationProcedure: {API},
	corev1connect.OrganizationServiceDeleteOrganizationProcedure: {API},

	// MailboxRelayService
	corev1connect.MailboxRelayServiceRelayMessageProcedure: {SMTP},

	// ReputationService
	corev1connect.ReputationServiceGetReputationProcedure: {API, MCP},

	// MailScanService
	corev1connect.MailScanServiceScanMessageProcedure: {Operator},

	// ScheduleService
	corev1connect.ScheduleServiceCreateScheduleProcedure: {API, MCP},
	corev1connect.ScheduleServiceGetScheduleProcedure:    {API},
	corev1connect.ScheduleServiceListSchedulesProcedure:  {API, MCP},
	corev1connect.ScheduleServicePauseScheduleProcedure:  {API},
	corev1connect.ScheduleServiceResumeScheduleProcedure: {API},
	corev1connect.ScheduleServiceCancelScheduleProcedure: {API, MCP},

	// CampaignService. Agents may draft and read campaigns; sending one
	// (schedule, pause, resume, cancel) is never reachable from a tool.
	corev1connect.CampaignServiceCreateCampaignProcedure:   {API, MCP},
	corev1connect.CampaignServiceGetCampaignProcedure:      {API, MCP},
	corev1connect.CampaignServiceListCampaignsProcedure:    {API, MCP},
	corev1connect.CampaignServiceUpdateCampaignProcedure:   {API},
	corev1connect.CampaignServiceScheduleCampaignProcedure: {API},
	corev1connect.CampaignServicePauseCampaignProcedure:    {API},
	corev1connect.CampaignServiceResumeCampaignProcedure:   {API},
	corev1connect.CampaignServiceCancelCampaignProcedure:   {API},

	// SettingsService. Agents may read and change the organization's own
	// values (settings.update asks the user to confirm a sensitive one);
	// staff overrides are AdminService, never reachable from an adapter.
	corev1connect.SettingsServiceListSettingsProcedure:  {API, MCP},
	corev1connect.SettingsServiceGetSettingProcedure:    {API, MCP},
	corev1connect.SettingsServiceUpdateSettingProcedure: {API, MCP},
	corev1connect.SettingsServiceResetSettingProcedure:  {API, MCP},

	// SchedulerService: concord-scheduler only. It leases due schedules under a
	// fencing epoch and runs them; nothing else may name an epoch.
	corev1connect.SchedulerServiceClaimDueSchedulesProcedure:  {Scheduler},
	corev1connect.SchedulerServiceExecuteScheduleRunProcedure: {Scheduler},
	corev1connect.SchedulerServiceRenewScheduleLeaseProcedure: {Scheduler},

	// SuppressionService
	corev1connect.SuppressionServiceCheckSuppressionProcedure:  {API, MCP},
	corev1connect.SuppressionServiceAddSuppressionProcedure:    {API},
	corev1connect.SuppressionServiceRemoveSuppressionProcedure: {API},
	corev1connect.SuppressionServiceListSuppressionsProcedure:  {API},

	// TemplateService
	corev1connect.TemplateServiceUpsertTemplateProcedure:       {API},
	corev1connect.TemplateServiceGetTemplateProcedure:          {API},
	corev1connect.TemplateServiceListTemplatesProcedure:        {API},
	corev1connect.TemplateServiceListTemplateVersionsProcedure: {API},
	corev1connect.TemplateServicePreviewTemplateProcedure:      {API},
	corev1connect.TemplateServiceValidateTemplateProcedure:     {API},
	corev1connect.TemplateServicePublishVersionProcedure:       {API},
	corev1connect.TemplateServiceDeleteTemplateProcedure:       {API},

	// BillingService
	corev1connect.BillingServiceCreateCheckoutSessionProcedure:       {API},
	corev1connect.BillingServiceCreatePortalSessionProcedure:         {API},
	corev1connect.BillingServiceCreateCreditCheckoutSessionProcedure: {API},
	corev1connect.AdminServiceSyncBillingPaymentMethodsProcedure:     {Operator},
	corev1connect.EdgeServiceHandleBillingWebhookProcedure:           {APIEdge},
	// CreditService: the read-only ledger; an agent may read the balance,
	// nothing writes through it (gifts and reversals are AdminService).
	corev1connect.CreditServiceGetCreditsProcedure:       {API, MCP},
	corev1connect.CreditServiceListCreditLedgerProcedure: {API, MCP},
	// UsageService
	corev1connect.UsageServiceGetUsageProcedure:      {API, MCP},
	corev1connect.UsageServiceGetPlanLimitsProcedure: {API, MCP},

	// WebhookService
	corev1connect.WebhookServiceCreateWebhookEndpointProcedure: {API},
	corev1connect.WebhookServiceListWebhookEndpointsProcedure:  {API},
	corev1connect.WebhookServiceDeleteWebhookEndpointProcedure: {API},
	corev1connect.WebhookServiceListWebhookDeliveriesProcedure: {API},
	corev1connect.WebhookServiceReplayWebhookDeliveryProcedure: {API},
}

// AllowedWorkloads returns the workloads allowed to call procedure (for
// example "/concord.core.v1.DeliveryService/DeliverMessage"); nil when the
// procedure is not listed, which means nobody. The slice must not be modified.
func AllowedWorkloads(procedure string) []Workload {
	return allowList[procedure]
}

// Procedures returns every listed procedure (for tests and documentation).
func Procedures() []string {
	procedures := make([]string, 0, len(allowList))
	for procedure := range allowList {
		procedures = append(procedures, procedure)
	}
	return procedures
}

// Workloads returns every workload that appears in the table, once each.
func Workloads() []Workload {
	seen := map[Workload]bool{}
	var workloads []Workload
	for _, allowed := range allowList {
		for _, workload := range allowed {
			if !seen[workload] {
				seen[workload] = true
				workloads = append(workloads, workload)
			}
		}
	}
	return workloads
}
