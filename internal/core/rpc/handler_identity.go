package rpc

import (
	"context"
	"log/slog"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

// identFail converts a use-case error for the wire and logs the causes the
// client never sees (internal and unavailable failures). Messages and
// metadata never carry secrets or message content.
func identFail(ctx context.Context, log *slog.Logger, procedure string, err error) error {
	cerr := ToConnect(err)
	if r, _, _ := reason.FromError(cerr); r == reason.Internal || r == reason.Unavailable {
		log.WarnContext(ctx, "rpc failed", "procedure", procedure, "reason", string(r), "error", err)
	}
	return cerr
}

func orDiscard(log *slog.Logger) *slog.Logger {
	if log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return log
}
