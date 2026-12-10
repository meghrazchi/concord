package model

import "fmt"

// CredentialInvalidation tells every Mail Core replica to forget cached
// authentications: the one credential CredentialID, or, when CredentialID is
// empty, every credential of OrgID. It carries opaque identifiers only.
type CredentialInvalidation struct {
	// OrgID is the organization the invalidation concerns.
	OrgID OrgID
	// CredentialID names one credential; empty means the whole organization.
	CredentialID CredentialID
}

// WholeOrg reports whether the invalidation covers every credential of the
// organization.
func (i CredentialInvalidation) WholeOrg() bool { return i.CredentialID == "" }

// Validate checks that the identifiers are well formed.
func (i CredentialInvalidation) Validate() error {
	if _, err := ParseOrgID(string(i.OrgID)); err != nil {
		return fmt.Errorf("credential invalidation: %w", err)
	}
	if i.WholeOrg() {
		return nil
	}
	if _, err := ParseCredentialID(string(i.CredentialID)); err != nil {
		return fmt.Errorf("credential invalidation: %w", err)
	}
	return nil
}
