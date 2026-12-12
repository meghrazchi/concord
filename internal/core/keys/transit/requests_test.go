package transit

import (
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
)

func TestNewGCMRefusesAWrongKeySize(t *testing.T) {
	t.Parallel()
	_, err := newGCM([]byte("short"))
	require.Error(t, err)
}

func TestSendOnceReportsRequestsItCannotBuild(t *testing.T) {
	t.Parallel()
	duration, err := noop.NewMeterProvider().Meter("test").Float64Histogram("d")
	require.NoError(t, err)
	badHost := &client{
		base: &url.URL{Scheme: "http", Host: "bad host"}, maxAttempts: 1, duration: duration, now: time.Now,
	}

	err = badHost.sendOnce(t.Context(), "encrypt", "/v1/x", "", map[string]string{"a": "b"}, nil)
	require.ErrorContains(t, err, "build encrypt request")

	err = badHost.sendOnce(t.Context(), "encrypt", "/v1/x", "", make(chan int), nil)
	require.ErrorContains(t, err, "encode encrypt request")
}
