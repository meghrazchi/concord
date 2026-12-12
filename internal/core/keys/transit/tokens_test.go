package transit

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokenSourceRenewsBeforeTheLeaseEnds(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_000, 0)
	logins := 0
	source := &tokenSource{
		now: func() time.Time { return now },
		login: func(context.Context) (string, time.Duration, error) {
			logins++
			return "token-" + string(rune('0'+logins)), 90 * time.Second, nil
		},
	}
	first, err := source.get(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "token-1", first)

	now = now.Add(59 * time.Second) // before two thirds of the lease
	again, err := source.get(t.Context())
	require.NoError(t, err)
	assert.Equal(t, first, again)
	assert.Equal(t, 1, logins)

	now = now.Add(2 * time.Second) // past 60 s
	renewed, err := source.get(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "token-2", renewed)
}

func TestTokenSourceWithoutALeaseRenewsAfterAMinute(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_000, 0)
	logins := 0
	source := &tokenSource{
		now: func() time.Time { return now },
		login: func(context.Context) (string, time.Duration, error) {
			logins++
			return "t", 0, nil
		},
	}
	_, _ = source.get(t.Context())
	now = now.Add(30 * time.Second)
	_, _ = source.get(t.Context())
	assert.Equal(t, 1, logins)
	now = now.Add(31 * time.Second)
	_, _ = source.get(t.Context())
	assert.Equal(t, 2, logins)
}

func TestTokenSourceLoginErrorIsReturnedAndNotCached(t *testing.T) {
	t.Parallel()
	fail := true
	source := &tokenSource{
		now: time.Now,
		login: func(context.Context) (string, time.Duration, error) {
			if fail {
				return "", 0, errors.New("down")
			}
			return "t", time.Hour, nil
		},
	}
	_, err := source.get(t.Context())
	require.Error(t, err)
	fail = false
	token, err := source.get(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "t", token)
}

func TestTokenSourceRejectIgnoresAReplacedToken(t *testing.T) {
	t.Parallel()
	logins := 0
	source := &tokenSource{
		now: time.Now,
		login: func(context.Context) (string, time.Duration, error) {
			logins++
			return []string{"", "a", "b"}[logins], time.Hour, nil
		},
	}
	old, _ := source.get(t.Context())
	require.True(t, source.reject(old))
	replaced, _ := source.get(t.Context())
	assert.Equal(t, "b", replaced)
	require.True(t, source.reject(old), "a stale rejection does not drop the new token")
	again, _ := source.get(t.Context())
	assert.Equal(t, "b", again)

	static := &tokenSource{static: "s"}
	assert.False(t, static.reject("s"))
	token, err := static.get(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "s", token)
}
