package staff

import (
	"fmt"

	"github.com/meghrazchi/concord/internal/platform/config"
)

// minSecretBytes is the shortest accepted secret.
const minSecretBytes = 32

// Config is the configuration both staff adapters share (concord-api
// --role=admin and concord-mcp --role=admin); embed it in the service's own
// configuration struct. Every secret comes from OpenBao through
// ExternalSecrets and is never logged.
type Config struct {
	// AdminToken is the AdminService service token (CONCORD_ADMIN_TOKEN, the
	// core's value, at least 32 bytes): the staff service identity.
	AdminToken string `env:"ADMIN_TOKEN,required"`
	// RosterFile is the staff roster (CONCORD_ADMIN_ROSTER_FILE), a JSON file
	// mounted from deploy/gitops that maps the Zero Trust subject to a staff
	// ID and role until the core's platform_staff table exists.
	RosterFile string `env:"ADMIN_ROSTER_FILE,required"`
	// IngressToken is the secret the Zero Trust proxy injects with the
	// identity (CONCORD_ADMIN_INGRESS_TOKEN, at least 32 bytes).
	IngressToken string `env:"ADMIN_INGRESS_TOKEN,required"`
	// SubjectHeader and IngressHeader name the proxy's headers
	// (CONCORD_ADMIN_SUBJECT_HEADER, CONCORD_ADMIN_INGRESS_HEADER).
	SubjectHeader string `env:"ADMIN_SUBJECT_HEADER" envDefault:"X-Concord-Staff-Subject"`
	IngressHeader string `env:"ADMIN_INGRESS_HEADER" envDefault:"X-Concord-Ingress-Token"`
}

// Secrets lists the secrets that must differ, by variable name.
func (c *Config) secrets() map[string]string {
	return map[string]string{"ADMIN_TOKEN": c.AdminToken, "ADMIN_INGRESS_TOKEN": c.IngressToken}
}

// ValidateStaff checks the shared variables.
func (c *Config) ValidateStaff() error {
	for name, secret := range c.secrets() {
		if len(secret) < minSecretBytes {
			return config.Invalid(name, "must be at least 32 bytes")
		}
	}
	if c.AdminToken == c.IngressToken {
		return config.Invalid("ADMIN_INGRESS_TOKEN", "must differ from CONCORD_ADMIN_TOKEN")
	}
	return nil
}

// LoadIdentity loads the roster file and returns the Zero Trust identity
// check over it.
func (c *Config) LoadIdentity() (*Identity, *Roster, error) {
	roster, err := LoadRoster(c.RosterFile)
	if err != nil {
		return nil, nil, fmt.Errorf("loading CONCORD_ADMIN_ROSTER_FILE: %w", err)
	}
	identity, err := NewIdentity(IdentityConfig{
		SubjectHeader: c.SubjectHeader, IngressHeader: c.IngressHeader, IngressToken: c.IngressToken, Roster: roster,
	})
	if err != nil {
		return nil, nil, err
	}
	return identity, roster, nil
}
