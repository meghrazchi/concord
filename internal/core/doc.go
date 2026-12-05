// Package core is the root of the Concord Mail Core (ADR-013): the only owner
// of tenant state and send policy. Packages below internal/core may be
// imported only by cmd/core (enforced by depguard); every other service talks
// to the Mail Core through the generated ConnectRPC clients in
// gen/concord/core/v1/corev1connect.
//
// Layout (see the architecture skill):
//
//   - model: domain types, IDs, sentinel errors and pure validation.
//   - ports: the interfaces the use cases need (stores, dispatcher, keys,
//     resolver, rate limiter, scanner, ID generator, clock) and, in
//     ports/porttest, the contract suites every driver must pass.
//   - store/memory: the in-memory store driver (tests, local development).
//   - idgen: the UUIDv7 ID generator.
//   - app: the composition root that selects drivers from configuration.
//
// Packages owned by later work (not present yet):
//
//   - tenancy: organizations, members, RBAC, WithTenantTx.
//   - credential: key issuance (internal/platform/authn format), Argon2id
//     hashing, Authenticate with cache and revocation fan-out.
//   - domain: domains, DNS plans, verification, DKIM keys and rotation.
//   - suppression: global and tenant suppression rules.
//   - message: SendMessage/SubmitMessage use cases, MIME assembly, outbox.
//   - policy: the pre-send gates of docs/DELIVERABILITY.md §2.
//   - rpc: ConnectRPC handlers mapping use cases to proto and reason codes.
//   - store/postgres: the PostgreSQL driver (sqlc, pgx, RLS).
package core
