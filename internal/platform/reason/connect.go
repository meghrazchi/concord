package reason

import (
	"errors"
	"maps"

	"connectrpc.com/connect"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
)

// NewError builds the Connect error the Mail Core returns for r. The error
// carries a google.rpc.ErrorInfo detail {reason: r, domain: "concord.dev",
// metadata}. msg is the human-readable message; when empty the default fix
// sentence is used. msg must not contain secrets or personal data.
//
// Unknown reasons are reported as INTERNAL so the wire contract never carries
// a code that is missing from the table.
func NewError(r Reason, msg string, metadata map[string]string) *connect.Error {
	info := MustInfo(r)
	if msg == "" {
		msg = info.Fix
	}
	cerr := connect.NewError(info.Code, errors.New(msg))
	detail, err := connect.NewErrorDetail(&errdetails.ErrorInfo{
		Reason:   string(info.Reason),
		Domain:   Domain,
		Metadata: maps.Clone(metadata),
	})
	if err == nil { // NewErrorDetail only fails for unmarshalable messages.
		cerr.AddDetail(detail)
	}
	return cerr
}

// Errorf is NewError without metadata.
func Errorf(r Reason, msg string) *connect.Error { return NewError(r, msg, nil) }

// FromError extracts the reason code and metadata from err.
//
// It looks for a Connect error (possibly wrapped) with a google.rpc.ErrorInfo
// detail in the concord.dev domain. When err is a Connect error without such a
// detail, the reason is derived from the Connect code (CodeFromConnect). ok is
// false only when err is nil or not a Connect error at all.
func FromError(err error) (r Reason, metadata map[string]string, ok bool) {
	if err == nil {
		return "", nil, false
	}
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return "", nil, false
	}
	for _, d := range cerr.Details() {
		v, derr := d.Value()
		if derr != nil {
			continue
		}
		info, isInfo := v.(*errdetails.ErrorInfo)
		if !isInfo || info.GetDomain() != Domain {
			continue
		}
		if parsed, known := Parse(info.GetReason()); known {
			return parsed, info.GetMetadata(), true
		}
	}
	return CodeFromConnect(cerr.Code()), nil, true
}

// CodeFromConnect maps a bare Connect code (for example from a proxy or a
// transport failure) to the closest reason.
func CodeFromConnect(c connect.Code) Reason {
	switch c {
	case connect.CodeUnauthenticated:
		return Unauthenticated
	case connect.CodePermissionDenied:
		return UnauthorizedScope
	case connect.CodeInvalidArgument, connect.CodeOutOfRange:
		return InvalidArgument
	case connect.CodeNotFound:
		return NotFound
	case connect.CodeAlreadyExists:
		return AlreadyExists
	case connect.CodeAborted:
		return IdempotencyConflict
	case connect.CodeResourceExhausted:
		return RateLimited
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return Unavailable
	default:
		return Internal
	}
}
