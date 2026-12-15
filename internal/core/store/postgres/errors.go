package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/meghrazchi/concord/internal/core/model"
)

// SQLSTATE codes the driver maps (PostgreSQL appendix A).
const (
	codeUniqueViolation      = "23505"
	codeForeignKeyViolation  = "23503"
	codeCheckViolation       = "23514"
	codeNotNullViolation     = "23502"
	codeInvalidText          = "22P02"
	codeStringTooLong        = "22001"
	codeNumericOutOfRange    = "22003"
	codeDatetimeFormat       = "22007"
	codeDatetimeOverflow     = "22008"
	codeBadEncoding          = "22021"
	codeUntranslatable       = "22P05"
	codeQueryCanceled        = "57014"
	codeSerializationFailure = "40001"
	codeDeadlock             = "40P01"
	codeLockNotAvailable     = "55P03"
)

// modelSentinels are the errors that already speak the port contract.
var modelSentinels = []error{
	model.ErrNotFound, model.ErrConflict, model.ErrInvalid, model.ErrIdempotencyConflict,
	model.ErrUnavailable, model.ErrUnauthenticated, model.ErrPermissionDenied, model.ErrLeaseStale, model.ErrScheduleState, model.ErrCampaignState,
}

// mapErr translates a driver error into the model sentinels at the store
// boundary. The result never contains the server's message or detail, which
// can echo row values (addresses, keys): only the operation, the SQLSTATE
// and the constraint name.
func mapErr(operation string, err error) error {
	if err == nil {
		return nil
	}
	for _, s := range modelSentinels {
		if errors.Is(err, s) {
			return err
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("postgres: %s: %w", operation, model.ErrNotFound)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("postgres: %s: %w", operation, contextCause(err))
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("postgres: %s: %s: %w", operation, describe(pgErr), sentinelFor(pgErr.Code))
	}
	if isConnectionError(err) {
		return fmt.Errorf("postgres: %s: connection failed: %w", operation, model.ErrUnavailable)
	}
	return fmt.Errorf("postgres: %s: %w", operation, err)
}

// errInternal marks a server error the ports do not model (for example a
// missing privilege); callers report it as INTERNAL.
var errInternal = errors.New("database error")

// sentinelFor maps a SQLSTATE to a model sentinel.
func sentinelFor(code string) error {
	switch code {
	case codeUniqueViolation:
		return model.ErrConflict
	case codeForeignKeyViolation:
		// The referenced organization, domain or message does not exist in
		// the tenant (composite foreign keys pin references to the tenant).
		return model.ErrNotFound
	case codeCheckViolation, codeNotNullViolation, codeInvalidText, codeStringTooLong, codeNumericOutOfRange,
		codeDatetimeFormat, codeDatetimeOverflow, codeBadEncoding, codeUntranslatable:
		return model.ErrInvalid
	case codeQueryCanceled, codeSerializationFailure, codeDeadlock, codeLockNotAvailable:
		return model.ErrUnavailable
	}
	switch {
	case strings.HasPrefix(code, "08"), // connection exception
		strings.HasPrefix(code, "53"),  // insufficient resources
		strings.HasPrefix(code, "57P"): // operator intervention (shutdown)
		return model.ErrUnavailable
	default:
		return errInternal
	}
}

func describe(e *pgconn.PgError) string {
	if e.ConstraintName != "" {
		return "SQLSTATE " + e.Code + " on " + e.ConstraintName
	}
	return "SQLSTATE " + e.Code
}

func contextCause(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return context.DeadlineExceeded
}

func isConnectionError(err error) bool {
	var netErr net.Error
	var connectErr *pgconn.ConnectError
	return errors.As(err, &connectErr) || errors.As(err, &netErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || pgconn.Timeout(err)
}
