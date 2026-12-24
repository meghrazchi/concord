package privacy

import (
	"context"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// organizationSections are the files of an organization export. Message
// bodies, the message log and mailbox mail are not among them
// (docs/COMPLIANCE.md section 2).
func (r *Runner) organizationSections(org model.OrgID) []section {
	tx := r.d.Tx
	sections := []section{
		{"organization.json", func(ctx context.Context) ([]record, error) {
			var out []record
			err := tx.InTenantTx(ctx, org, func(ctx context.Context, s ports.Stores) error {
				o, err := s.Organizations.GetOrganization(ctx, org)
				out = []record{{"id": o.ID, "slug": o.Slug, "name": o.Name, "plan": o.Plan, "created_at": o.CreatedAt}}
				return err //nolint:wrapcheck // wrapped by build.
			})
			return out, err //nolint:wrapcheck // wrapped by build.
		}},
		{"api_keys.json", func(ctx context.Context) ([]record, error) {
			return tenantPages(ctx, tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.Credential], error) {
				return s.Credentials.ListCredentials(ctx, org, true, p)
			}, func(c model.Credential) record {
				return record{
					"id": c.ID, "name": c.Name, "kind": c.Kind, "scopes": c.Scopes, "domain_id": c.DomainID,
					"allowed_from": c.AllowedFrom, "created_at": c.CreatedAt, "last_used_at": c.LastUsedAt, "revoked_at": c.RevokedAt,
				}
			})
		}},
		{"domains.json", func(ctx context.Context) ([]record, error) {
			return tenantPages(ctx, tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.Domain], error) {
				return s.Domains.ListDomains(ctx, org, p)
			}, func(d model.Domain) record {
				return record{"id": d.ID, "name": d.Name, "status": d.Status, "created_at": d.CreatedAt, "verified_at": d.VerifiedAt}
			})
		}},
		{"suppressions.json", func(ctx context.Context) ([]record, error) {
			return tenantPages(ctx, tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.Suppression], error) {
				return s.Suppressions.ListSuppressions(ctx, org, model.SuppressionFilter{}, p)
			}, func(x model.Suppression) record {
				return record{"id": x.ID, "email": x.Email, "reason": x.Reason, "stream": x.Stream, "created_at": x.CreatedAt}
			})
		}},
		r.auditSection(org, model.AuditFilter{}),
	}
	sections = append(sections, r.contentSections(org)...)
	if r.d.Identity != nil {
		sections = append(sections, r.memberSections(org)...)
	}
	return sections
}

// contentSections are the marketing and delivery configuration of an
// organization; a store the deployment does not have is left out.
func (r *Runner) contentSections(org model.OrgID) []section {
	tx := r.d.Tx
	return []section{
		{"contacts.json", func(ctx context.Context) ([]record, error) {
			return tenantPages(ctx, tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.Contact], error) {
				if s.Contacts == nil {
					return model.Page[model.Contact]{}, nil
				}
				return s.Contacts.ListContacts(ctx, org, model.ContactFilter{}, p)
			}, func(c model.Contact) record {
				return record{
					"id": c.ID, "email": c.Email, "attributes": c.Attributes, "timezone": c.Timezone, "status": c.Status,
					"consent": c.Consent, "double_opt_in_at": c.DoubleOptInAt, "created_at": c.CreatedAt, "updated_at": c.UpdatedAt,
				}
			})
		}},
		{"templates.json", func(ctx context.Context) ([]record, error) { return r.templates(ctx, org) }},
		{"campaigns.json", func(ctx context.Context) ([]record, error) {
			return tenantPages(ctx, tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.Campaign], error) {
				if s.Campaigns == nil {
					return model.Page[model.Campaign]{}, nil
				}
				return s.Campaigns.ListCampaigns(ctx, org, p)
			}, func(c model.Campaign) record {
				return record{
					"id": c.ID, "name": c.Name, "status": c.Status, "from": c.From, "template_slug": c.TemplateSlug,
					"variables": c.Variables, "created_at": c.CreatedAt, "completed_at": c.CompletedAt,
				}
			})
		}},
		{"webhooks.json", func(ctx context.Context) ([]record, error) {
			return tenantPages(ctx, tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.WebhookEndpoint], error) {
				if s.Webhooks == nil {
					return model.Page[model.WebhookEndpoint]{}, nil
				}
				return s.Webhooks.ListWebhookEndpoints(ctx, org, p)
			}, func(e model.WebhookEndpoint) record {
				return record{"id": e.ID, "url": e.URL, "events": e.Events, "active": e.Active, "created_at": e.CreatedAt}
			})
		}},
		{"mailboxes.json", func(ctx context.Context) ([]record, error) { return r.mailboxes(ctx, org) }},
	}
}

// templates lists every template with its versions.
func (r *Runner) templates(ctx context.Context, org model.OrgID) ([]record, error) {
	out := []record{}
	var found []model.Template
	_, err := tenantPages(ctx, r.d.Tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.Template], error) {
		if s.Templates == nil {
			return model.Page[model.Template]{}, nil
		}
		return s.Templates.ListTemplates(ctx, org, p)
	}, func(t model.Template) record { found = append(found, t); return nil })
	if err != nil {
		return nil, err
	}
	for i := range found {
		t := found[i]
		versions, err := tenantPages(ctx, r.d.Tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.TemplateVersion], error) {
			return s.Templates.ListTemplateVersions(ctx, org, t.ID, p)
		}, func(v model.TemplateVersion) record {
			return record{"number": v.Number, "subject": v.Subject, "mjml": v.MJMLSource, "text": v.PlainText}
		})
		if err != nil {
			return nil, err
		}
		out = append(out, record{"id": t.ID, "slug": t.Slug, "name": t.Name, "stream": t.Stream, "created_at": t.CreatedAt, "versions": versions})
	}
	return out, nil
}

// mailboxes lists the mailboxes and aliases of every domain.
func (r *Runner) mailboxes(ctx context.Context, org model.OrgID) ([]record, error) {
	var domains []model.Domain
	_, err := tenantPages(ctx, r.d.Tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.Domain], error) {
		return s.Domains.ListDomains(ctx, org, p)
	}, func(d model.Domain) record { domains = append(domains, d); return nil })
	if err != nil {
		return nil, err
	}
	out := []record{}
	for i := range domains {
		domain := domains[i]
		boxes, err := tenantPages(ctx, r.d.Tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.Mailbox], error) {
			if s.Inbox == nil {
				return model.Page[model.Mailbox]{}, nil
			}
			return s.Inbox.ListMailboxes(ctx, org, domain.ID, p)
		}, func(m model.Mailbox) record {
			return record{"address": m.LocalPart + "@" + domain.Name, "retention_days": m.RetentionDays, "created_at": m.CreatedAt}
		})
		if err != nil {
			return nil, err
		}
		aliases, err := tenantPages(ctx, r.d.Tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.Alias], error) {
			if s.Inbox == nil {
				return model.Page[model.Alias]{}, nil
			}
			return s.Inbox.ListAliases(ctx, org, domain.ID, p)
		}, func(a model.Alias) record {
			return record{"alias": a.LocalPart + "@" + domain.Name, "targets": a.Targets, "created_at": a.CreatedAt}
		})
		if err != nil {
			return nil, err
		}
		out = append(out, append(boxes, aliases...)...)
	}
	return out, nil
}

func (r *Runner) memberSections(org model.OrgID) []section {
	return []section{
		{"members.json", func(ctx context.Context) ([]record, error) {
			return pages(func(p model.PageRequest) (model.Page[model.Membership], error) {
				return r.d.Identity.ListMembers(ctx, org, p)
			}, func(m model.Membership) record {
				return record{"user_id": m.UserID, "email": m.Email, "role": m.Role, "created_at": m.CreatedAt}
			})
		}},
		{"invitations.json", func(ctx context.Context) ([]record, error) {
			pending, err := r.d.Identity.ListInvitations(ctx, org, r.d.Clock.Now())
			if err != nil {
				return nil, err //nolint:wrapcheck // wrapped by build.
			}
			out := make([]record, 0, len(pending))
			for i := range pending {
				out = append(out, record{"email": pending[i].Email, "role": pending[i].Role, "expires_at": pending[i].ExpiresAt})
			}
			return out, nil
		}},
	}
}

// userSections are the files of a user export: the account, and the user's
// own actions in the organization the export was asked in.
func (r *Runner) userSections(org model.OrgID, user model.UserID) []section {
	sections := make([]section, 0, 6) // the audit log and the five account files
	sections = append(sections, r.auditSection(org, model.AuditFilter{ActorType: model.ActorUser, ActorID: string(user)}))
	identity := r.d.Identity
	if identity == nil {
		return sections
	}
	return append(sections,
		section{"profile.json", func(ctx context.Context) ([]record, error) {
			u, err := identity.GetUser(ctx, user)
			if err != nil {
				return nil, err //nolint:wrapcheck // wrapped by build.
			}
			return []record{{
				"id": u.ID, "email": u.Email, "email_verified_at": u.EmailVerifiedAt, "totp_enabled_at": u.TOTPEnabledAt,
				"password_changed_at": u.PasswordChangedAt, "created_at": u.CreatedAt,
			}}, nil
		}},
		section{"memberships.json", func(ctx context.Context) ([]record, error) {
			mine, err := identity.ListUserMemberships(ctx, user)
			if err != nil {
				return nil, err //nolint:wrapcheck // wrapped by build.
			}
			out := make([]record, 0, len(mine))
			for i := range mine {
				out = append(out, record{"organization_id": mine[i].OrgID, "role": mine[i].Role, "created_at": mine[i].CreatedAt})
			}
			return out, nil
		}},
		section{"sessions.json", func(ctx context.Context) ([]record, error) {
			sessions, err := identity.ListSessions(ctx, user, r.d.Clock.Now())
			if err != nil {
				return nil, err //nolint:wrapcheck // wrapped by build.
			}
			out := make([]record, 0, len(sessions))
			for i := range sessions {
				s := sessions[i]
				out = append(out, record{"id": s.ID, "ip": s.IP, "user_agent": s.UserAgent, "created_at": s.CreatedAt, "last_seen_at": s.LastSeenAt})
			}
			return out, nil
		}},
		section{"passkeys.json", func(ctx context.Context) ([]record, error) {
			keys, err := identity.ListPasskeys(ctx, user)
			if err != nil {
				return nil, err //nolint:wrapcheck // wrapped by build.
			}
			out := make([]record, 0, len(keys))
			for i := range keys {
				out = append(out, record{"id": keys[i].ID, "name": keys[i].Name, "created_at": keys[i].CreatedAt, "last_used_at": keys[i].LastUsedAt})
			}
			return out, nil
		}},
		section{"security_events.json", func(ctx context.Context) ([]record, error) {
			return pages(func(p model.PageRequest) (model.Page[model.IdentityEvent], error) {
				return identity.ListIdentityEvents(ctx, user, p)
			}, func(e model.IdentityEvent) record {
				return record{"action": e.Action, "result": e.Result, "ip": e.IP, "occurred_at": e.OccurredAt}
			})
		}},
	)
}
