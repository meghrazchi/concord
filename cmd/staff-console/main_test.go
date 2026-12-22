package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/platform/service"
)

// A binary without its export refuses to start: the image of a build that
// skipped the web step must not run.
func TestRunRefusesToStartWithoutAnExport(t *testing.T) {
	t.Parallel()
	assert.Equal(t, service.ExitConfigError, run(t.Context(), map[string]string{}))
}

func TestServiceName(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "concord-staff-console", serviceName)
}
