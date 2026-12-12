package httpapi

import (
	"net/http"
	"slices"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// Shape limits of the inbox endpoints. The core decides which values are
// acceptable (docs/INBOX.md); these bounds only keep the adapter's input
// small and printable.
const (
	maxLocalPartLen    = 64
	maxAliasTargets    = 20
	maxAliasTargetLen  = 254
	maxRoutePatternLen = 64
	maxRouteURLLen     = 2048
	maxRetentionDays   = 3650
)

type inboundSettingsJSON struct {
	DomainID  string  `json:"domain_id"`
	Enabled   bool    `json:"enabled"`
	Shard     *string `json:"shard"`
	UpdatedAt *string `json:"updated_at"`
}

func toInboundSettings(s *corev1.InboundSettings) inboundSettingsJSON {
	return inboundSettingsJSON{
		DomainID: s.GetDomainId(), Enabled: s.GetEnabled(), Shard: nonEmpty(s.GetShard()), UpdatedAt: rfc3339(s.GetUpdateTime()),
	}
}

type mailboxJSON struct {
	ID            string  `json:"id"`
	DomainID      string  `json:"domain_id"`
	LocalPart     string  `json:"local_part"`
	Address       string  `json:"address"`
	QuotaBytes    int64   `json:"quota_bytes"`
	OwnerUserID   *string `json:"owner_user_id"`
	Active        bool    `json:"active"`
	Status        string  `json:"status"`
	StatusReason  *string `json:"status_reason"`
	RetentionDays int32   `json:"retention_days"`
	CreatedAt     *string `json:"created_at"`
	UpdatedAt     *string `json:"updated_at"`
}

func toMailbox(m *corev1.Mailbox) mailboxJSON {
	return mailboxJSON{
		ID: m.GetId(), DomainID: m.GetDomainId(), LocalPart: m.GetLocalPart(), Address: m.GetAddress(),
		QuotaBytes: m.GetQuotaBytes(), OwnerUserID: nonEmpty(m.GetOwnerUserId()), Active: m.GetActive(),
		Status: enumName(m.GetStatus().String(), "MAILBOX_STATUS_"), StatusReason: nonEmpty(m.GetStatusReason()),
		RetentionDays: m.GetRetentionDays(), CreatedAt: rfc3339(m.GetCreateTime()), UpdatedAt: rfc3339(m.GetUpdateTime()),
	}
}

type aliasJSON struct {
	ID        string   `json:"id"`
	DomainID  string   `json:"domain_id"`
	LocalPart string   `json:"local_part"`
	Address   string   `json:"address"`
	Targets   []string `json:"targets"`
	CreatedAt *string  `json:"created_at"`
}

func toAlias(a *corev1.Alias) aliasJSON {
	targets := a.GetTargets()
	if targets == nil {
		targets = []string{}
	}
	return aliasJSON{
		ID: a.GetId(), DomainID: a.GetDomainId(), LocalPart: a.GetLocalPart(), Address: a.GetAddress(),
		Targets: targets, CreatedAt: rfc3339(a.GetCreateTime()),
	}
}

// inboundRouteJSON never has the signing secret: only the create response
// carries it, once.
type inboundRouteJSON struct {
	ID           string  `json:"id"`
	DomainID     string  `json:"domain_id"`
	MatchPattern string  `json:"match_pattern"`
	WebhookURL   string  `json:"webhook_url"`
	StripReplies bool    `json:"strip_replies"`
	CreatedAt    *string `json:"created_at"`
}

func toInboundRoute(r *corev1.InboundRoute) inboundRouteJSON {
	return inboundRouteJSON{
		ID: r.GetId(), DomainID: r.GetDomainId(), MatchPattern: r.GetMatchPattern(), WebhookURL: r.GetWebhookUrl(),
		StripReplies: r.GetStripReplies(), CreatedAt: rfc3339(r.GetCreateTime()),
	}
}

// subID validates the second identifier path parameter name.
func subID(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	id := r.PathValue(name)
	if id == "" || len(id) > maxIDLen || !printableASCII(id) {
		invalid(w, r, name, name+" is not a valid identifier.")
		return "", false
	}
	return id, true
}

// domainAndSub reads the domain ID and a second identifier.
func domainAndSub(w http.ResponseWriter, r *http.Request, name string) (domainID, sub string, ok bool) {
	if domainID, ok = pathID(w, r); !ok {
		return "", "", false
	}
	if sub, ok = subID(w, r, name); !ok {
		return "", "", false
	}
	return domainID, sub, true
}

// ---- inbound settings ----

func (a *API) getInboundSettings(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetInboundSettingsRequest{DomainId: id}, a.inbox.GetInboundSettings)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toInboundSettings(res.GetSettings()))
}

type updateInboundRequest struct {
	Enabled *bool `json:"enabled"`
}

func (a *API) updateInboundSettings(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	var in updateInboundRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Enabled == nil {
		invalid(w, r, "enabled", "enabled is required: true or false.")
		return
	}
	res, ok := call(a, w, r, &corev1.UpdateInboundSettingsRequest{DomainId: id, Enabled: *in.Enabled, IdempotencyKey: key},
		a.inbox.UpdateInboundSettings)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toInboundSettings(res.GetSettings()))
}

// ---- mailboxes ----

type createMailboxRequest struct {
	LocalPart   string `json:"local_part"`
	QuotaBytes  int64  `json:"quota_bytes"`
	OwnerUserID string `json:"owner_user_id"`
}

func validLocalPart(s string, allowCatchAll bool) bool {
	if allowCatchAll && s == "*" {
		return true
	}
	return s != "" && len(s) <= maxLocalPartLen && printableASCII(s)
}

func validOwner(s string) bool { return len(s) <= maxIDLen && (s == "" || printableASCII(s)) }

func (a *API) createMailbox(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in createMailboxRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	switch {
	case !validLocalPart(in.LocalPart, false):
		invalid(w, r, "local_part", "local_part is required: the part before @, at most 64 characters.")
		return
	case in.QuotaBytes < 0:
		invalid(w, r, "quota_bytes", "quota_bytes must not be negative (omit it for the default, 10 GiB).")
		return
	case !validOwner(in.OwnerUserID):
		invalid(w, r, "owner_user_id", "owner_user_id must be a user ID (usr_...).")
		return
	}
	res, ok := call(a, w, r, &corev1.CreateMailboxRequest{
		DomainId: id, LocalPart: in.LocalPart, QuotaBytes: in.QuotaBytes, OwnerUserId: in.OwnerUserID, IdempotencyKey: key,
	}, a.inbox.CreateMailbox)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, toMailbox(res.GetMailbox()))
}

func (a *API) listMailboxes(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListMailboxesRequest{DomainId: id, Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}},
		a.inbox.ListMailboxes)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetMailboxes(), toMailbox), res.GetPage().GetNextPageToken()))
}

func (a *API) getMailbox(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetMailboxRequest{DomainId: id, MailboxId: mbx}, a.inbox.GetMailbox)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toMailbox(res.GetMailbox()))
}

// updateMailboxRequest has only optional fields: an absent field keeps its
// value; owner_user_id "" clears the owner.
type updateMailboxRequest struct {
	QuotaBytes  *int64  `json:"quota_bytes"`
	Active      *bool   `json:"active"`
	OwnerUserID *string `json:"owner_user_id"`
	// RetentionDays keeps mail that many days (0 keeps it until the user
	// deletes it).
	RetentionDays *int32 `json:"retention_days"`
}

// problem names the first invalid field of the request and says why; the
// message is empty when the request is acceptable.
func (in updateMailboxRequest) problem() (field, message string) {
	switch {
	case in.QuotaBytes == nil && in.Active == nil && in.OwnerUserID == nil && in.RetentionDays == nil:
		return "", "Set at least one of quota_bytes, active, owner_user_id or retention_days."
	case in.RetentionDays != nil && (*in.RetentionDays < 0 || *in.RetentionDays > maxRetentionDays):
		return "retention_days", "retention_days must be 0 (keep mail) or between 1 and 3650."
	case in.QuotaBytes != nil && *in.QuotaBytes <= 0:
		return "quota_bytes", "quota_bytes must be a positive number of bytes."
	case in.OwnerUserID != nil && !validOwner(*in.OwnerUserID):
		return "owner_user_id", "owner_user_id must be a user ID (usr_...) or empty to clear it."
	}
	return "", ""
}

func (a *API) updateMailbox(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	var in updateMailboxRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if field, message := in.problem(); message != "" {
		invalid(w, r, field, message)
		return
	}
	res, ok := call(a, w, r, &corev1.UpdateMailboxRequest{
		DomainId: id, MailboxId: mbx, QuotaBytes: in.QuotaBytes, Active: in.Active, OwnerUserId: in.OwnerUserID, RetentionDays: in.RetentionDays, IdempotencyKey: key,
	}, a.inbox.UpdateMailbox)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toMailbox(res.GetMailbox()))
}

func (a *API) deleteMailbox(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.DeleteMailboxRequest{DomainId: id, MailboxId: mbx, IdempotencyKey: key}, a.inbox.DeleteMailbox); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- aliases ----

type createAliasRequest struct {
	LocalPart string   `json:"local_part"`
	Targets   []string `json:"targets"`
}

func (a *API) createAlias(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in createAliasRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	switch {
	case !validLocalPart(in.LocalPart, true):
		invalid(w, r, "local_part", `local_part is required: the part before @ (at most 64 characters), or "*" for the catch-all.`)
		return
	case len(in.Targets) == 0 || len(in.Targets) > maxAliasTargets:
		invalid(w, r, "targets", "targets must list between 1 and 20 mailbox addresses.")
		return
	case slices.ContainsFunc(in.Targets, func(s string) bool { return s == "" || len(s) > maxAliasTargetLen || !printableASCII(s) }):
		invalid(w, r, "targets", "a target is empty or not an address of at most 254 characters.")
		return
	}
	res, ok := call(a, w, r, &corev1.CreateAliasRequest{DomainId: id, LocalPart: in.LocalPart, Targets: in.Targets, IdempotencyKey: key},
		a.inbox.CreateAlias)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, toAlias(res.GetAlias()))
}

func (a *API) listAliases(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListAliasesRequest{DomainId: id, Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}},
		a.inbox.ListAliases)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetAliases(), toAlias), res.GetPage().GetNextPageToken()))
}

func (a *API) deleteAlias(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, als, ok := domainAndSub(w, r, "alias_id")
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.DeleteAliasRequest{DomainId: id, AliasId: als, IdempotencyKey: key}, a.inbox.DeleteAlias); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- inbound routes ----

type createRouteRequest struct {
	MatchPattern string `json:"match_pattern"`
	WebhookURL   string `json:"webhook_url"`
	StripReplies bool   `json:"strip_replies"`
}

func (a *API) createInboundRoute(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in createRouteRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	switch {
	case in.MatchPattern == "" || len(in.MatchPattern) > maxRoutePatternLen || !printableASCII(in.MatchPattern):
		invalid(w, r, "match_pattern", "match_pattern is required: a local-part pattern of at most 64 characters, for example reply+*.")
		return
	case in.WebhookURL == "" || len(in.WebhookURL) > maxRouteURLLen || !printableASCII(in.WebhookURL):
		invalid(w, r, "webhook_url", "webhook_url is required: an https URL of at most 2048 characters.")
		return
	}
	res, ok := call(a, w, r, &corev1.CreateInboundRouteRequest{
		DomainId: id, MatchPattern: in.MatchPattern, WebhookUrl: in.WebhookURL, StripReplies: in.StripReplies, IdempotencyKey: key,
	}, a.inbox.CreateInboundRoute)
	if !ok {
		return
	}
	// The signing secret is shown once: responses are never cached (no-store
	// on every response) and never logged.
	writeJSON(w, r, http.StatusCreated, struct {
		Route         inboundRouteJSON `json:"route"`
		SigningSecret string           `json:"signing_secret"`
	}{toInboundRoute(res.GetRoute()), res.GetSigningSecret()})
}

func (a *API) listInboundRoutes(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListInboundRoutesRequest{DomainId: id, Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}},
		a.inbox.ListInboundRoutes)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetRoutes(), toInboundRoute), res.GetPage().GetNextPageToken()))
}

func (a *API) getInboundRoute(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, rte, ok := domainAndSub(w, r, "route_id")
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetInboundRouteRequest{DomainId: id, RouteId: rte}, a.inbox.GetInboundRoute)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toInboundRoute(res.GetRoute()))
}

func (a *API) deleteInboundRoute(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, rte, ok := domainAndSub(w, r, "route_id")
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.DeleteInboundRouteRequest{DomainId: id, RouteId: rte, IdempotencyKey: key}, a.inbox.DeleteInboundRoute); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
