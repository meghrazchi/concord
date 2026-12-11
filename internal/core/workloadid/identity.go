package workloadid

import "fmt"

// Identity is a verified caller: the Kubernetes service account its pod runs
// as.
type Identity struct {
	// Namespace is the namespace of the service account.
	Namespace string
	// ServiceAccount is the name of the service account.
	ServiceAccount string
}

// Workload is the workload name of the identity, which is its service
// account name.
func (i Identity) Workload() Workload { return Workload(i.ServiceAccount) }

// SPIFFEID is spiffe://<trustDomain>/ns/<namespace>/sa/<service account>, the
// same form Istio uses for the AuthorizationPolicy principals.
func (i Identity) SPIFFEID(trustDomain string) string {
	return fmt.Sprintf("spiffe://%s/ns/%s/sa/%s", trustDomain, i.Namespace, i.ServiceAccount)
}
