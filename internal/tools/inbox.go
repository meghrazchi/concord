package tools

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// Scopes of the inbox tools.
const (
	ScopeInboxRead  = "inbox:read"
	ScopeInboxWrite = "inbox:write"
)

// The inbox tools read and create a domain's mailboxes and aliases
// (docs/INBOX.md). Deliberately absent: inbound route creation (it would
// let an agent send a domain's inbound mail to any URL) and every delete
// (destructive). Those stay on the REST API and the console.

type inboxListInput struct {
	Domain string `json:"domain"`
	Limit  int32  `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

func (in inboxListInput) page() *corev1.PageRequest {
	return &corev1.PageRequest{PageSize: in.Limit, PageToken: in.Cursor}
}

type mailboxOut struct {
	ID           string `json:"id"`
	Address      string `json:"address"`
	LocalPart    string `json:"local_part"`
	QuotaBytes   int64  `json:"quota_bytes"`
	Active       bool   `json:"active"`
	Status       string `json:"status"`
	StatusReason string `json:"status_reason,omitempty"`
	OwnerUserID  string `json:"owner_user_id,omitempty"`
	CreatedAt    string `json:"created_at,omitempty"`
}

func toMailboxOut(m *corev1.Mailbox) mailboxOut {
	return mailboxOut{
		ID: m.GetId(), Address: m.GetAddress(), LocalPart: m.GetLocalPart(), QuotaBytes: m.GetQuotaBytes(),
		Active: m.GetActive(), Status: enumName(m.GetStatus().String(), "MAILBOX_STATUS_"), StatusReason: m.GetStatusReason(),
		OwnerUserID: m.GetOwnerUserId(), CreatedAt: timeString(m.GetCreateTime()),
	}
}

type aliasOut struct {
	ID        string   `json:"id"`
	Address   string   `json:"address"`
	LocalPart string   `json:"local_part"`
	CatchAll  bool     `json:"catch_all"`
	Targets   []string `json:"targets"`
	CreatedAt string   `json:"created_at,omitempty"`
}

func toAliasOut(a *corev1.Alias) aliasOut {
	return aliasOut{
		ID: a.GetId(), Address: a.GetAddress(), LocalPart: a.GetLocalPart(), CatchAll: a.GetLocalPart() == "*",
		Targets: append([]string{}, a.GetTargets()...), CreatedAt: timeString(a.GetCreateTime()),
	}
}

type routeOut struct {
	ID           string `json:"id"`
	MatchPattern string `json:"match_pattern"`
	WebhookURL   string `json:"webhook_url"`
	StripReplies bool   `json:"strip_replies"`
	CreatedAt    string `json:"created_at,omitempty"`
}

type mailboxesOutput struct {
	DomainID   string       `json:"domain_id"`
	Mailboxes  []mailboxOut `json:"mailboxes"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

type aliasesOutput struct {
	DomainID   string     `json:"domain_id"`
	Aliases    []aliasOut `json:"aliases"`
	NextCursor string     `json:"next_cursor,omitempty"`
}

type routesOutput struct {
	DomainID   string     `json:"domain_id"`
	Routes     []routeOut `json:"routes"`
	NextCursor string     `json:"next_cursor,omitempty"`
}

func inboxListMailboxes(domains corev1connect.DomainServiceClient, client corev1connect.InboxServiceClient) Tool {
	return Tool{
		Name:  "inbox.list_mailboxes",
		Title: "List a domain's mailboxes",
		Description: "Lists the mailboxes of a domain of your organization, newest first: address, quota, whether it " +
			"is active, and its provisioning status (provisioning until the mail server has it, then active; failed " +
			"with a status_reason when the mail server refused it). Pass next_cursor back as cursor for the next " +
			"page. Read-only.",
		Scope:        ScopeInboxRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("inbox.list_mailboxes.input"),
		OutputSchema: mustSchema("inbox.list_mailboxes.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in inboxListInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			id, err := resolveDomainID(ctx, domains, call, in.Domain)
			if err != nil {
				return nil, err
			}
			resp, err := client.ListMailboxes(ctx, coreRequest(call, &corev1.ListMailboxesRequest{DomainId: id, Page: in.page()}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			out := mailboxesOutput{DomainID: id, Mailboxes: []mailboxOut{}, NextCursor: resp.Msg.GetPage().GetNextPageToken()}
			for _, m := range resp.Msg.GetMailboxes() {
				out.Mailboxes = append(out.Mailboxes, toMailboxOut(m))
			}
			return out, nil
		},
	}
}

func inboxListAliases(domains corev1connect.DomainServiceClient, client corev1connect.InboxServiceClient) Tool {
	return Tool{
		Name:  "inbox.list_aliases",
		Title: "List a domain's aliases",
		Description: "Lists the aliases of a domain of your organization, newest first: the address (local part * is " +
			"the domain's catch-all) and the mailboxes it delivers to. Pass next_cursor back as cursor for the next " +
			"page. Read-only.",
		Scope:        ScopeInboxRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("inbox.list_aliases.input"),
		OutputSchema: mustSchema("inbox.list_aliases.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in inboxListInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			id, err := resolveDomainID(ctx, domains, call, in.Domain)
			if err != nil {
				return nil, err
			}
			resp, err := client.ListAliases(ctx, coreRequest(call, &corev1.ListAliasesRequest{DomainId: id, Page: in.page()}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			out := aliasesOutput{DomainID: id, Aliases: []aliasOut{}, NextCursor: resp.Msg.GetPage().GetNextPageToken()}
			for _, a := range resp.Msg.GetAliases() {
				out.Aliases = append(out.Aliases, toAliasOut(a))
			}
			return out, nil
		},
	}
}

func inboxListRoutes(domains corev1connect.DomainServiceClient, client corev1connect.InboxServiceClient) Tool {
	return Tool{
		Name:  "inbox.list_inbound_routes",
		Title: "List a domain's inbound routes",
		Description: "Lists the inbound routes of a domain of your organization, newest first: which address pattern " +
			"(for example reply+*) is parsed into JSON and posted to which webhook URL instead of a mailbox. Signing " +
			"secrets are never returned. Routes are created and deleted through the REST API or the console, not by " +
			"a tool. Read-only.",
		Scope:        ScopeInboxRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("inbox.list_inbound_routes.input"),
		OutputSchema: mustSchema("inbox.list_inbound_routes.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in inboxListInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			id, err := resolveDomainID(ctx, domains, call, in.Domain)
			if err != nil {
				return nil, err
			}
			resp, err := client.ListInboundRoutes(ctx, coreRequest(call, &corev1.ListInboundRoutesRequest{DomainId: id, Page: in.page()}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			out := routesOutput{DomainID: id, Routes: []routeOut{}, NextCursor: resp.Msg.GetPage().GetNextPageToken()}
			for _, r := range resp.Msg.GetRoutes() {
				out.Routes = append(out.Routes, routeOut{
					ID: r.GetId(), MatchPattern: r.GetMatchPattern(), WebhookURL: r.GetWebhookUrl(),
					StripReplies: r.GetStripReplies(), CreatedAt: timeString(r.GetCreateTime()),
				})
			}
			return out, nil
		},
	}
}

type createMailboxInput struct {
	Domain         string `json:"domain"`
	LocalPart      string `json:"local_part"`
	QuotaBytes     int64  `json:"quota_bytes,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// idempotencyOr returns key, or a fresh one with prefix when key is empty.
func idempotencyOr(key, prefix string) string {
	if key != "" {
		return key
	}
	return prefix + randomHex(16)
}

func inboxCreateMailbox(domains corev1connect.DomainServiceClient, client corev1connect.InboxServiceClient) Tool {
	return Tool{
		Name:  "inbox.create_mailbox",
		Title: "Create a mailbox",
		Description: "Creates a mailbox local_part@domain on a domain of your organization that has inbound mail " +
			"enabled. The quota defaults to 10 GiB (1 MiB to 1 TiB). The mailbox is provisioning until the mail " +
			"server has it, usually within seconds; check it with inbox.list_mailboxes. Use it only when the user " +
			"asks for a mailbox. It never sends mail. Fails with ALREADY_EXISTS when a mailbox or alias already has " +
			"the address, and INVALID_ARGUMENT when inbound mail is not enabled for the domain. Reuse the same " +
			"idempotency_key when retrying.",
		Scope:        ScopeInboxWrite,
		Risk:         RiskWrite,
		InputSchema:  mustSchema("inbox.create_mailbox.input"),
		OutputSchema: mustSchema("inbox.create_mailbox.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in createMailboxInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			id, err := resolveDomainID(ctx, domains, call, in.Domain)
			if err != nil {
				return nil, err
			}
			resp, err := client.CreateMailbox(ctx, coreRequest(call, &corev1.CreateMailboxRequest{
				DomainId: id, LocalPart: in.LocalPart, QuotaBytes: in.QuotaBytes,
				IdempotencyKey: idempotencyOr(in.IdempotencyKey, "mbx-"),
			}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			return struct {
				Mailbox mailboxOut `json:"mailbox"`
			}{toMailboxOut(resp.Msg.GetMailbox())}, nil
		},
	}
}

type createAliasInput struct {
	Domain         string   `json:"domain"`
	LocalPart      string   `json:"local_part"`
	Targets        []string `json:"targets"`
	Confirm        bool     `json:"confirm"`
	IdempotencyKey string   `json:"idempotency_key,omitempty"`
}

// createAliasConfirmation asks a human before a catch-all: it makes the
// domain accept mail for every address, which attracts spam.
func createAliasConfirmation(input json.RawMessage) string {
	var in createAliasInput
	if err := json.Unmarshal(input, &in); err != nil || in.LocalPart != "*" {
		return ""
	}
	return fmt.Sprintf("Create a catch-all for %s? Mail to every unknown address will be delivered to %d mailbox(es); catch-alls attract spam.",
		truncate(in.Domain, 253), len(in.Targets))
}

func inboxCreateAlias(domains corev1connect.DomainServiceClient, client corev1connect.InboxServiceClient) Tool {
	return Tool{
		Name:  "inbox.create_alias",
		Title: "Create an alias",
		Description: "Creates an alias local_part@domain that delivers to 1-20 mailboxes of your organization, on a " +
			"domain with inbound mail enabled. Local part * creates the domain's catch-all (mail to any unknown " +
			"address), which attracts spam and needs the user's confirmation. Targets must be existing mailbox " +
			"addresses the user named. It never sends mail. Fails with ALREADY_EXISTS when a mailbox or alias already " +
			"has the address. Reuse the same idempotency_key when retrying.",
		Scope:        ScopeInboxWrite,
		Risk:         RiskWrite,
		InputSchema:  mustSchema("inbox.create_alias.input"),
		OutputSchema: mustSchema("inbox.create_alias.output"),
		Confirmation: createAliasConfirmation,
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in createAliasInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			id, err := resolveDomainID(ctx, domains, call, in.Domain)
			if err != nil {
				return nil, err
			}
			resp, err := client.CreateAlias(ctx, coreRequest(call, &corev1.CreateAliasRequest{
				DomainId: id, LocalPart: in.LocalPart, Targets: in.Targets,
				IdempotencyKey: idempotencyOr(in.IdempotencyKey, "als-"),
			}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			return struct {
				Alias aliasOut `json:"alias"`
			}{toAliasOut(resp.Msg.GetAlias())}, nil
		},
	}
}
