// Package webhook is the customer outbound webhook use case (docs/API.md §5,
// docs/INTEGRATIONS.md §5): endpoint management (WebhookService), the
// transactional fan-out of organization events into deliveries (Fanout),
// and the background Dispatcher that signs and posts them with retries.
//
// Security properties:
//
//   - Endpoint URLs are https on public addresses only (URLPolicy): the
//     host is resolved at creation and refused when any address is
//     loopback, private, link-local, CGNAT, multicast, unspecified or
//     reserved, for IPv4 and IPv6. The delivery driver (ports.WebhookPoster)
//     checks the connected address again on every request, defeating DNS
//     rebinding, and never follows redirects.
//   - Signing secrets ("whsec_...") are generated from crypto/rand, shown
//     once, and stored envelope-encrypted by the ports.KeyManager with
//     org_id and endpoint id as associated data.
//   - Deliveries are signed exactly like pkg/webhook.Sign (one algorithm,
//     one implementation): X-Concord-Signature: t=<unix>,v1=<hex
//     HMAC-SHA256(secret, t + "." + body)>, with X-Concord-Event-Id.
//   - URLs, secrets and payloads are never logged.
package webhook

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Idempotency operations and audit actions.
const (
	OperationCreate = "webhook.create"
	OperationReplay = "webhook.replay"
	ActionCreate    = "webhook.create"
	ActionDelete    = "webhook.delete"
	ActionReplay    = "webhook.replay"
	ActionEnable    = "webhook.enable"
)

// SecretPrefix starts every signing secret.
const SecretPrefix = "whsec_"

// secretBytes is the entropy of a signing secret.
const secretBytes = 32

// Deps are the dependencies of Service; all but Notify are required.
type Deps struct {
	// Webhooks reads endpoints and deliveries outside transactions.
	Webhooks ports.WebhookStore
	// Tx runs writes atomically with their audit events.
	Tx ports.Transactor
	// Idempotency reserves idempotency keys of Create and Replay.
	Idempotency ports.IdempotencyStore
	// Keys seals signing secrets.
	Keys ports.KeyManager
	// Resolver resolves endpoint hosts for the SSRF check.
	Resolver ports.HostResolver
	// IDs generates endpoint and delivery IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records create, delete and replay.
	Audit *audit.Recorder
	// Policy decides which URLs are accepted.
	Policy URLPolicy
	// Notify, when set, is called after a replay is committed to wake the
	// dispatcher.
	Notify func()
}

// Service implements the WebhookService use cases. It is safe for
// concurrent use.
type Service struct {
	d      Deps
	once   audit.Idempotent
	random io.Reader
}

// New validates deps and returns the service.
func New(d Deps) (*Service, error) {
	if d.Webhooks == nil || d.Tx == nil || d.Idempotency == nil || d.Keys == nil || d.Resolver == nil ||
		d.IDs == nil || d.Clock == nil || d.Audit == nil {
		return nil, errors.New("webhook: every dependency except Notify is required")
	}
	if d.Notify == nil {
		d.Notify = func() {}
	}
	return &Service{d: d, once: audit.Idempotent{Store: d.Idempotency, Tx: d.Tx, Clock: d.Clock}, random: rand.Reader}, nil
}

// SecretAAD is the associated data that binds a sealed signing secret to
// its endpoint.
func SecretAAD(orgID model.OrgID, id model.WebhookEndpointID) []byte {
	return []byte("webhook.secret|" + string(orgID) + "|" + string(id))
}

func requireScope(p model.Principal, scope model.Scope) error {
	if p.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !p.HasScope(scope) {
		return model.ErrPermissionDenied
	}
	return nil
}

// CreateInput describes an endpoint to create.
type CreateInput struct {
	// URL is the endpoint URL.
	URL string
	// Events are the event types to subscribe to.
	Events []string
	// IdempotencyKey makes retries return the same endpoint and secret.
	IdempotencyKey string
}

// Created is a new endpoint with its signing secret, shown once.
type Created struct {
	// Endpoint is the stored endpoint.
	Endpoint model.WebhookEndpoint
	// Secret is the signing secret ("whsec_..."); its bytes are the HMAC key.
	Secret string
}

// Create registers an endpoint for the caller's organization (webhook:write).
// The URL is validated and its host resolved before anything is stored.
// A replay with the same idempotency key, from the same credential, returns
// the same endpoint and secret.
func (s *Service) Create(ctx context.Context, p model.Principal, in CreateInput) (Created, error) {
	if err := requireScope(p, model.ScopeWebhookWrite); err != nil {
		return Created{}, err
	}
	rawURL, host, err := s.d.Policy.ParseURL(in.URL)
	if err != nil {
		return Created{}, err
	}
	events, err := ParseEvents(in.Events)
	if err != nil {
		return Created{}, err
	}
	if err := s.d.Policy.CheckHost(ctx, s.d.Resolver, host); err != nil {
		return Created{}, err
	}
	fields := []string{string(p.CredentialID), rawURL}
	for _, e := range events {
		fields = append(fields, string(e))
	}
	var created Created
	out, err := s.once.Run(ctx, p.OrgID, OperationCreate, in.IdempotencyKey, audit.RequestHash(fields...),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var err error
			if created, err = s.create(ctx, tx, p, rawURL, events); err != nil {
				return "", nil, err
			}
			return string(created.Endpoint.ID), nil, nil
		})
	if err != nil {
		return Created{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if !out.Replayed {
		return created, nil
	}
	return s.reveal(ctx, p.OrgID, model.WebhookEndpointID(out.ResourceID))
}

func (s *Service) create(ctx context.Context, tx ports.Stores, p model.Principal, rawURL string, events []model.WebhookEventType) (Created, error) {
	n, err := tx.Webhooks.CountWebhookEndpoints(ctx, p.OrgID)
	if err != nil {
		return Created{}, fmt.Errorf("webhook: count endpoints: %w", err)
	}
	if n >= ports.MaxWebhookEndpoints {
		return Created{}, model.Invalid("url", fmt.Sprintf("the organization already has the maximum of %d endpoints; delete one first", ports.MaxWebhookEndpoints))
	}
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return Created{}, fmt.Errorf("webhook: new id: %w", err)
	}
	var raw [secretBytes]byte
	if _, err := io.ReadFull(s.random, raw[:]); err != nil {
		return Created{}, fmt.Errorf("webhook: generating the secret: %w", err)
	}
	secret := SecretPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	e := model.WebhookEndpoint{
		ID: model.NewWebhookEndpointID(u), OrgID: p.OrgID, URL: rawURL, Events: events, Active: true,
		CreatedAt: s.d.Clock.Now(),
	}
	if e.SecretSealed, err = s.d.Keys.Encrypt(ctx, []byte(secret), SecretAAD(p.OrgID, e.ID)); err != nil {
		return Created{}, fmt.Errorf("webhook: sealing the secret: %w", err)
	}
	if err := tx.Webhooks.CreateWebhookEndpoint(ctx, p.OrgID, e); err != nil {
		return Created{}, fmt.Errorf("webhook: create: %w", err)
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionCreate}); err != nil {
		return Created{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return Created{Endpoint: e, Secret: secret}, nil
}

// reveal returns a stored endpoint with its opened secret (idempotent
// replays of Create).
func (s *Service) reveal(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) (Created, error) {
	e, err := s.d.Webhooks.GetWebhookEndpoint(ctx, orgID, id)
	if err != nil {
		return Created{}, fmt.Errorf("webhook: replay: %w", err)
	}
	secret, err := s.d.Keys.Decrypt(ctx, e.SecretSealed, SecretAAD(orgID, id))
	if err != nil {
		return Created{}, fmt.Errorf("webhook: opening the secret: %w", err)
	}
	return Created{Endpoint: e, Secret: string(secret)}, nil
}

// List returns the organization's endpoints, newest first (webhook:read).
func (s *Service) List(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.WebhookEndpoint], error) {
	if err := requireScope(p, model.ScopeWebhookRead); err != nil {
		return model.Page[model.WebhookEndpoint]{}, err
	}
	out, err := s.d.Webhooks.ListWebhookEndpoints(ctx, p.OrgID, page)
	if err != nil {
		return model.Page[model.WebhookEndpoint]{}, fmt.Errorf("webhook: list: %w", err)
	}
	return out, nil
}

// Delete deletes an endpoint and its deliveries (webhook:write). The
// idempotency key is validated only: deleting twice reports not found.
func (s *Service) Delete(ctx context.Context, p model.Principal, rawID, idempotencyKey string) error {
	if err := requireScope(p, model.ScopeWebhookWrite); err != nil {
		return err
	}
	id, err := model.ParseWebhookEndpointID(rawID)
	if err != nil {
		return fmt.Errorf("webhook: %w", err)
	}
	if idempotencyKey != "" {
		if err := model.ValidateIdempotencyKey(idempotencyKey); err != nil {
			return fmt.Errorf("webhook: %w", err)
		}
	}
	return s.d.Tx.InTenantTx(ctx, p.OrgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // errors are wrapped inside
		if err := tx.Webhooks.DeleteWebhookEndpoint(ctx, p.OrgID, id); err != nil {
			return fmt.Errorf("webhook: delete: %w", err)
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionDelete}); err != nil {
			return err //nolint:wrapcheck // audit errors are already wrapped
		}
		return nil
	})
}

// ListDeliveries returns an endpoint's deliveries, newest first
// (webhook:read).
func (s *Service) ListDeliveries(ctx context.Context, p model.Principal, rawEndpointID string, page model.PageRequest) (model.Page[model.WebhookDelivery], error) {
	if err := requireScope(p, model.ScopeWebhookRead); err != nil {
		return model.Page[model.WebhookDelivery]{}, err
	}
	id, err := model.ParseWebhookEndpointID(rawEndpointID)
	if err != nil {
		return model.Page[model.WebhookDelivery]{}, fmt.Errorf("webhook: %w", err)
	}
	out, err := s.d.Webhooks.ListWebhookDeliveries(ctx, p.OrgID, id, page)
	if err != nil {
		return model.Page[model.WebhookDelivery]{}, fmt.Errorf("webhook: list deliveries: %w", err)
	}
	return out, nil
}

// Replay queues a new delivery of the same event (same event ID and
// payload) to the same endpoint, due at once (webhook:write). Replaying a
// delivery of a disabled endpoint enables the endpoint again (a replay says
// the receiver is fixed; docs/API.md §5): without that, the deliveries
// dead-lettered by the outage that disabled it could never be replayed. The
// same idempotency key returns the same new delivery.
func (s *Service) Replay(ctx context.Context, p model.Principal, rawDeliveryID, idempotencyKey string) (model.WebhookDelivery, error) {
	if err := requireScope(p, model.ScopeWebhookWrite); err != nil {
		return model.WebhookDelivery{}, err
	}
	id, err := model.ParseWebhookDeliveryID(rawDeliveryID)
	if err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("webhook: %w", err)
	}
	var replayed model.WebhookDelivery
	out, err := s.once.Run(ctx, p.OrgID, OperationReplay, idempotencyKey, audit.RequestHash(string(p.CredentialID), string(id)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var err error
			if replayed, err = s.replay(ctx, tx, p, id); err != nil {
				return "", nil, err
			}
			return string(replayed.ID), nil, nil
		})
	if err != nil {
		return model.WebhookDelivery{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		d, err := s.d.Webhooks.GetWebhookDelivery(ctx, p.OrgID, model.WebhookDeliveryID(out.ResourceID))
		if err != nil {
			return model.WebhookDelivery{}, fmt.Errorf("webhook: replay: %w", err)
		}
		return d, nil
	}
	s.d.Notify()
	return replayed, nil
}

func (s *Service) replay(ctx context.Context, tx ports.Stores, p model.Principal, id model.WebhookDeliveryID) (model.WebhookDelivery, error) {
	orig, err := tx.Webhooks.GetWebhookDelivery(ctx, p.OrgID, id)
	if err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("webhook: replay: %w", err)
	}
	e, err := tx.Webhooks.GetWebhookEndpoint(ctx, p.OrgID, orig.EndpointID)
	if err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("webhook: replay: endpoint: %w", err)
	}
	if !e.Active {
		if _, err := tx.Webhooks.EnableWebhookEndpoint(ctx, p.OrgID, e.ID); err != nil {
			return model.WebhookDelivery{}, fmt.Errorf("webhook: replay: enable the endpoint: %w", err)
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionEnable}); err != nil {
			return model.WebhookDelivery{}, err //nolint:wrapcheck // audit errors are already wrapped
		}
	}
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("webhook: new id: %w", err)
	}
	now := s.d.Clock.Now()
	d := model.WebhookDelivery{
		ID: model.NewWebhookDeliveryID(u), OrgID: p.OrgID, EndpointID: orig.EndpointID, EventID: orig.EventID,
		EventType: orig.EventType, Payload: orig.Payload, Status: model.WebhookPending, CreatedAt: now, NextRetryAt: now,
	}
	if err := tx.Webhooks.EnqueueWebhookDeliveries(ctx, p.OrgID, []model.WebhookDelivery{d}); err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("webhook: replay: enqueue: %w", err)
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionReplay}); err != nil {
		return model.WebhookDelivery{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return d, nil
}
