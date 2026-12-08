package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/config"
)

func TestValidate(t *testing.T) {
	t.Parallel()
	ok := Config{CoreURL: "http://core:8080", PublicURL: "https://mcp.concord.example"}
	require.NoError(t, ok.Validate())
	ok.AuthorizationServer = "https://console.concord.example/"
	require.NoError(t, ok.Validate())

	for name, change := range map[string]func(*Config){
		"core url":       func(c *Config) { c.CoreURL = "core" },
		"public path":    func(c *Config) { c.PublicURL = "https://mcp.concord.example/mcp" },
		"public url":     func(c *Config) { c.PublicURL = "mcp" },
		"prod http":      func(c *Config) { c.Env = config.EnvProd; c.PublicURL = "http://mcp.concord.example" },
		"issuer path":    func(c *Config) { c.AuthorizationServer = "https://console.concord.example/oauth" },
		"issuer query":   func(c *Config) { c.AuthorizationServer = "https://console.concord.example?x=1" },
		"issuer scheme":  func(c *Config) { c.AuthorizationServer = "console.concord.example" },
		"issuer http":    func(c *Config) { c.Env = config.EnvProd; c.AuthorizationServer = "http://console.concord.example" },
		"issuer user":    func(c *Config) { c.AuthorizationServer = "https://u@console.concord.example" },
		"issuer garbage": func(c *Config) { c.AuthorizationServer = "%zz" },
	} {
		c := ok
		change(&c)
		assert.Error(t, c.Validate(), name)
	}
}
