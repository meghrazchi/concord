// Package workload carries the caller's workload identity to the Mail Core.
//
// Istio runs in ambient mode, so ztunnel terminates mTLS and the core never
// sees the peer certificate. Instead each adapter pod mounts a Kubernetes
// projected service account token whose audience is Audience, and presents
// it in HeaderName on every core call. The core verifies it offline and maps
// it to a SPIFFE ID (internal/core/workloadid, ADR-022 addendum).
//
// This package is the client half: a http.RoundTripper that reads the
// token file (kubelet rotates it) and sets the header. It is outside
// internal/core so every adapter and concordctl can import it.
package workload

// HeaderName carries the projected service account token. Tenant and service
// credentials keep using Authorization, unchanged.
const HeaderName = "Concord-Workload-Token"

// Audience is the audience of the projected token: only the Mail Core
// accepts it, so a token captured from an adapter cannot be replayed at
// another service.
const Audience = "concord-core"
