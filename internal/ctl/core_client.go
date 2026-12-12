package ctl

import (
	"net/http"

	"github.com/meghrazchi/concord/internal/platform/workload"
)

// EnvWorkloadTokenFile names the file with the operator's workload token.
const EnvWorkloadTokenFile = "CONCORD_WORKLOAD_TOKEN_FILE"

// coreHTTPClient returns the client for Mail Core calls. concordctl runs
// outside the cluster, usually through `kubectl port-forward`, so it has no
// projected service account token. When the core enforces workload identity
// the operator mints one for the concord-operator service account, which is
// allowed only the RPCs concordctl calls (AdminService, FeedbackIngestService
// and MailScanService):
//
//	kubectl -n concord create token concord-operator \
//	  --audience concord-core --duration 10m > "$CONCORD_WORKLOAD_TOKEN_FILE"
//
// Creating the token needs the RBAC right to create serviceaccounts/token,
// which is what restricts the staff tooling to operators. Without the
// variable nothing is sent (dev, compose).
func coreHTTPClient(sio IO) *http.Client {
	return workload.Wrap(sio.HTTPClient, lookupEnv(sio, EnvWorkloadTokenFile))
}
