package backend_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/search/backend"
)

func load(t *testing.T, env map[string]string) (backend.Config, error) {
	t.Helper()
	var c backend.Config
	err := config.Load(&c, config.WithEnvironment(env))
	return c, err
}

func TestDefaults(t *testing.T) {
	t.Parallel()
	c, err := load(t, map[string]string{})
	require.NoError(t, err)
	ix, err := backend.Open(c, backend.Options{Env: config.EnvDev})
	require.NoError(t, err)
	assert.Equal(t, "memory", ix.Name())
	o := c.IndexerOptions()
	assert.Equal(t, 500, o.MaxBatch)
	assert.Equal(t, 4096, o.QueueSize)
}

func TestMeilisearch(t *testing.T) {
	t.Parallel()
	c, err := load(t, map[string]string{
		"CONCORD_SEARCH_DRIVER": "meilisearch", "CONCORD_SEARCH_URL": "http://meilisearch:7700",
		"CONCORD_SEARCH_SEARCH_KEY": "not-a-real-search-key", "CONCORD_SEARCH_SEARCH_KEY_UID": "uid", // gitleaks:allow
	})
	require.NoError(t, err)
	ix, err := backend.Open(c, backend.Options{Env: config.EnvProd})
	require.NoError(t, err)
	assert.Equal(t, "meilisearch", ix.Name())

	c.SearchKey = "short"
	_, err = backend.Open(c, backend.Options{})
	require.Error(t, err, "the driver's own checks apply")
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		env  map[string]string
		vars []string
	}{
		"unknown driver":   {map[string]string{"CONCORD_SEARCH_DRIVER": "elastic"}, []string{"CONCORD_SEARCH_DRIVER"}},
		"meili needs url":  {map[string]string{"CONCORD_SEARCH_DRIVER": "meilisearch", "CONCORD_SEARCH_INDEX_KEY": "k"}, []string{"CONCORD_SEARCH_URL"}},
		"meili needs keys": {map[string]string{"CONCORD_SEARCH_DRIVER": "meilisearch", "CONCORD_SEARCH_URL": "http://m"}, []string{"CONCORD_SEARCH_INDEX_KEY"}},
		"key needs uid":    {map[string]string{"CONCORD_SEARCH_DRIVER": "meilisearch", "CONCORD_SEARCH_URL": "http://m", "CONCORD_SEARCH_SEARCH_KEY": "k"}, []string{"CONCORD_SEARCH_SEARCH_KEY_UID"}},
		"ttl":              {map[string]string{"CONCORD_SEARCH_TOKEN_TTL": "2h"}, []string{"CONCORD_SEARCH_TOKEN_TTL"}},
		"timeouts":         {map[string]string{"CONCORD_SEARCH_TIMEOUT": "0s"}, []string{"CONCORD_SEARCH_TIMEOUT"}},
		"batch":            {map[string]string{"CONCORD_SEARCH_BATCH_SIZE": "0"}, []string{"CONCORD_SEARCH_BATCH_SIZE"}},
		"queue":            {map[string]string{"CONCORD_SEARCH_QUEUE_SIZE": "0"}, []string{"CONCORD_SEARCH_QUEUE_SIZE"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, tc.env)
			require.ErrorIs(t, err, config.ErrInvalid)
			for _, v := range tc.vars {
				assert.Contains(t, err.Error(), v)
			}
		})
	}
	c, err := load(t, map[string]string{})
	require.NoError(t, err)
	_, err = backend.Open(c, backend.Options{Env: config.EnvProd})
	require.ErrorContains(t, err, "memory is not allowed")
	c.Driver = "x"
	_, err = backend.Open(c, backend.Options{})
	require.Error(t, err)
}

func TestNoneTurnsSearchOff(t *testing.T) {
	t.Parallel()
	c, err := load(t, map[string]string{"CONCORD_SEARCH_DRIVER": "none"})
	require.NoError(t, err)
	assert.False(t, c.Enabled())
	_, err = backend.Open(c, backend.Options{Env: config.EnvProd})
	require.ErrorIs(t, err, backend.ErrDisabled, "production may turn search off")

	c.Driver = "memory"
	assert.True(t, c.Enabled())
}
