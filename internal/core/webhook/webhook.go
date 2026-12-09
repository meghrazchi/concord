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
func New(deps Deps) (*Service, error) {
	if deps.Webhooks == nil || deps.Tx == nil || deps.Idempotency == nil || deps.Keys == nil || deps.Resolver == nil ||
		deps.IDs == nil || deps.Clock == nil || deps.Audit == nil {
		return nil, errors.New("webhook: every dependency except Notify is required")
	}
	if deps.Notify == nil {
		deps.Notify = func() {}
	}
	return &Service{d: deps, once: audit.Idempotent{Store: deps.Idempotency, Tx: deps.Tx, Clock: deps.Clock}, random: rand.Reader}, nil
}

// SecretAAD is the associated data that binds a sealed signing secret to
// its endpoint.
func SecretAAD(orgID model.OrgID, id model.WebhookEndpointID) []byte {
	return []byte("webhook.secret|" + string(orgID) + "|" + string(id))
}

func requireScope(principal model.Principal, scope model.Scope) error {
	if principal.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !principal.HasScope(scope) {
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
func (s *Service) Create(ctx context.Context, principal model.Principal, in CreateInput) (Created, error) {
	if err := requireScope(principal, model.ScopeWebhookWrite); err != nil {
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
	fields := []string{principal.ActorID(), rawURL}
	for _, eventType := range events {
		fields = append(fields, string(eventType))
	}
	var created Created
	out, err := s.once.Run(ctx, principal.OrgID, OperationCreate, in.IdempotencyKey, audit.RequestHash(fields...),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var err error
			if created, err = s.createEndpoint(ctx, tx, principal, rawURL, events); err != nil {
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
	return s.reveal(ctx, principal.OrgID, model.WebhookEndpointID(out.ResourceID))
}

func (s *Service) createEndpoint(ctx context.Context, tx ports.Stores, principal model.Principal, rawURL string, events []model.WebhookEventType) (Created, error) {
	endpointUUID, err := s.d.IDs.NewUUID()
	if err != nil {
		return Created{}, fmt.Errorf("webhook: new id: %w", err)
	}
	var raw [secretBytes]byte
	if _, err := io.ReadFull(s.random, raw[:]); err != nil {
		return Created{}, fmt.Errorf("webhook: generating the secret: %w", err)
	}
	secret := SecretPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	endpoint := model.WebhookEndpoint{
		ID: model.NewWebhookEndpointID(endpointUUID), OrgID: principal.OrgID, URL: rawURL, Events: events, Active: true,
		CreatedAt: s.d.Clock.Now(),
	}
	if endpoint.SecretSealed, err = s.d.Keys.Encrypt(ctx, []byte(secret), SecretAAD(principal.OrgID, endpoint.ID)); err != nil {
		return Created{}, fmt.Errorf("webhook: sealing the secret: %w", err)
	}
	// The store enforces ports.MaxWebhookEndpoints atomically with the
	// insert (a count here could go stale under concurrent creates).
	if err := tx.Webhooks.CreateWebhookEndpoint(ctx, principal.OrgID, endpoint); err != nil {
		return Created{}, fmt.Errorf("webhook: create: %w", err)
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionCreate}); err != nil {
		return Created{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return Created{Endpoint: endpoint, Secret: secret}, nil
}

// reveal returns a stored endpoint with its opened secret (idempotent
// replays of Create).
func (s *Service) reveal(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) (Created, error) {
	endpoint, err := s.d.Webhooks.GetWebhookEndpoint(ctx, orgID, id)
	if err != nil {
		return Created{}, fmt.Errorf("webhook: replay: %w", err)
	}
	secret, err := s.d.Keys.Decrypt(ctx, endpoint.SecretSealed, SecretAAD(orgID, id))
	if err != nil {
		return Created{}, fmt.Errorf("webhook: opening the secret: %w", err)
	}
	return Created{Endpoint: endpoint, Secret: string(secret)}, nil
}

// List returns the organization's endpoints, newest first (webhook:read).
func (s *Service) List(ctx context.Context, principal model.Principal, page model.PageRequest) (model.Page[model.WebhookEndpoint], error) {
	if err := requireScope(principal, model.ScopeWebhookRead); err != nil {
		return model.Page[model.WebhookEndpoint]{}, err
	}
	out, err := s.d.Webhooks.ListWebhookEndpoints(ctx, principal.OrgID, page)
	if err != nil {
		return model.Page[model.WebhookEndpoint]{}, fmt.Errorf("webhook: list: %w", err)
	}
	return out, nil
}

// Delete deletes an endpoint and its deliveries (webhook:write). The
// idempotency key is validated only: deleting twice reports not found.
func (s *Service) Delete(ctx context.Context, principal model.Principal, rawID, idempotencyKey string) error {
	if err := requireScope(principal, model.ScopeWebhookWrite); err != nil {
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
	return s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // errors are wrapped inside
		if err := tx.Webhooks.DeleteWebhookEndpoint(ctx, principal.OrgID, id); err != nil {
			return fmt.Errorf("webhook: delete: %w", err)
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionDelete}); err != nil {
			return err //nolint:wrapcheck // audit errors are already wrapped
		}
		return nil
	})
}

// ListDeliveries returns an endpoint's deliveries, newest first
// (webhook:read).
func (s *Service) ListDeliveries(ctx context.Context, principal model.Principal, rawEndpointID string, page model.PageRequest) (model.Page[model.WebhookDelivery], error) {
	if err := requireScope(principal, model.ScopeWebhookRead); err != nil {
		return model.Page[model.WebhookDelivery]{}, err
	}
	id, err := model.ParseWebhookEndpointID(rawEndpointID)
	if err != nil {
		return model.Page[model.WebhookDelivery]{}, fmt.Errorf("webhook: %w", err)
	}
	out, err := s.d.Webhooks.ListWebhookDeliveries(ctx, principal.OrgID, id, page)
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
func (s *Service) Replay(ctx context.Context, principal model.Principal, rawDeliveryID, idempotencyKey string) (model.WebhookDelivery, error) {
	if err := requireScope(principal, model.ScopeWebhookWrite); err != nil {
		return model.WebhookDelivery{}, err
	}
	id, err := model.ParseWebhookDeliveryID(rawDeliveryID)
	if err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("webhook: %w", err)
	}
	var replayed model.WebhookDelivery
	out, err := s.once.Run(ctx, principal.OrgID, OperationReplay, idempotencyKey, audit.RequestHash(principal.ActorID(), string(id)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var err error
			if replayed, err = s.enqueueReplay(ctx, tx, principal, id); err != nil {
				return "", nil, err
			}
			return string(replayed.ID), nil, nil
		})
	if err != nil {
		return model.WebhookDelivery{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		delivery, err := s.d.Webhooks.GetWebhookDelivery(ctx, principal.OrgID, model.WebhookDeliveryID(out.ResourceID))
		if err != nil {
			return model.WebhookDelivery{}, fmt.Errorf("webhook: replay: %w", err)
		}
		return delivery, nil
	}
	s.d.Notify()
	return replayed, nil
}

func (s *Service) enqueueReplay(ctx context.Context, tx ports.Stores, principal model.Principal, id model.WebhookDeliveryID) (model.WebhookDelivery, error) {
	original, err := tx.Webhooks.GetWebhookDelivery(ctx, principal.OrgID, id)
	if err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("webhook: replay: %w", err)
	}
	endpoint, err := tx.Webhooks.GetWebhookEndpoint(ctx, principal.OrgID, original.EndpointID)
	if err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("webhook: replay: endpoint: %w", err)
	}
	if !endpoint.Active {
		if _, err := tx.Webhooks.EnableWebhookEndpoint(ctx, principal.OrgID, endpoint.ID); err != nil {
			return model.WebhookDelivery{}, fmt.Errorf("webhook: replay: enable the endpoint: %w", err)
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionEnable}); err != nil {
			return model.WebhookDelivery{}, err //nolint:wrapcheck // audit errors are already wrapped
		}
	}
	deliveryUUID, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("webhook: new id: %w", err)
	}
	now := s.d.Clock.Now()
	delivery := model.WebhookDelivery{
		ID: model.NewWebhookDeliveryID(deliveryUUID), OrgID: principal.OrgID, EndpointID: original.EndpointID, EventID: original.EventID,
		EventType: original.EventType, Payload: original.Payload, Status: model.WebhookPending, CreatedAt: now, NextRetryAt: now,
	}
	if err := tx.Webhooks.EnqueueWebhookDeliveries(ctx, principal.OrgID, []model.WebhookDelivery{delivery}); err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("webhook: replay: enqueue: %w", err)
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionReplay}); err != nil {
		return model.WebhookDelivery{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return delivery, nil
}
