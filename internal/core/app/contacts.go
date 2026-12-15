package app

import (
	"fmt"
	"log/slog"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/certificate"
	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/tracking"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// addContacts serves ContactService and builds the import runner Start runs.
// Double opt-in tokens are sealed with the unsubscribe keyring
// (CONCORD_UNSUBSCRIBE_SECRETS); without it contacts still work, new
// unknown-provenance contacts wait in pending, and confirmation is off.
func (c *Core) addContacts(drivers Drivers, services *rpc.Services, keyring *unsubscribe.Codec, ids ports.IDGenerator,
	clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	if drivers.Blobs == nil || drivers.Stores.Contacts == nil {
		return nil
	}
	deps := contact.Deps{
		Tx: drivers.Tx, Idempotency: drivers.Stores.Idempotency, IDs: ids, Clock: clk, Audit: rec, Blobs: drivers.Blobs, Logger: log, Meter: drivers.Meter,
	}
	if keyring != nil {
		confirm, err := contact.NewConfirmCodec(keyring)
		if err != nil {
			return fmt.Errorf("app: contact confirmation: %w", err)
		}
		deps.Confirm = confirm
	}
	svc, err := contact.NewService(deps)
	if err != nil {
		return fmt.Errorf("app: contacts: %w", err)
	}
	c.Contacts = svc
	services.Contacts = rpc.NewContactHandler(svc, log)
	c.ContactImports, err = contact.NewRunner(contact.RunnerDeps{
		Contacts: drivers.Stores.Contacts, Tx: drivers.Tx, Blobs: drivers.Blobs, IDs: ids, Clock: clk, Logger: log, Meter: drivers.Meter,
	}, contact.RunnerConfig{})
	if err != nil {
		return fmt.Errorf("app: contact imports: %w", err)
	}
	return nil
}

// addContactsAndEdge serves ContactService, then EdgeService, which confirms
// contacts through the contact use case.
func (c *Core) addContactsAndEdge(cfg Config, services *rpc.Services, drivers Drivers, doms *domain.Service, certs *certificate.Service,
	codec *unsubscribe.Codec, trackingSvc *tracking.Service, ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	if err := c.addContacts(drivers, services, codec, ids, clk, rec, log); err != nil {
		return err
	}
	return addEdgeService(cfg, services, drivers, doms, certs, codec, trackingSvc, c.Contacts, ids, clk, rec, log)
}
