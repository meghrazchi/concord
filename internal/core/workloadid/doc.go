// Package workloadid identifies the workload that calls the Mail Core and
// checks it against the per-RPC allow-list (ADR-022 decision 2 and its
// addendum).
//
// Istio runs in ambient mode: ztunnel terminates mTLS, so the core never sees
// the peer certificate. Each adapter instead presents a Kubernetes projected
// service account token (audience concord-core) in the Concord-Workload-Token
// header (internal/platform/workload). The Verifier checks it offline against
// the cluster's JWKS and maps it to a SPIFFE ID; the Interceptor then allows
// or refuses the call by procedure.
//
// This is defense in depth. The Istio AuthorizationPolicy still limits which
// service accounts reach the core, and tenant credentials and service tokens
// still authenticate every call that passes.
package workloadid
