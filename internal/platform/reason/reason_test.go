package reason_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestTableIsComplete(t *testing.T) {
	t.Parallel()
	want := []reason.Reason{
		"UNAUTHENTICATED", "UNAUTHORIZED_SCOPE", "MFA_REQUIRED", "IP_NOT_ALLOWED", "SSO_REQUIRED", "INVALID_ARGUMENT", "INVALID_RECIPIENT",
		"MESSAGE_TOO_LARGE", "NOT_FOUND", "ALREADY_EXISTS", "IDEMPOTENCY_CONFLICT", "DOMAIN_NOT_VERIFIED",
		"DOMAIN_NOT_ALIGNED", "DOMAIN_IN_USE", "DOMAIN_ALREADY_VERIFIED", "DISPUTE_STATE_CONFLICT", "LEASE_STALE", "SCHEDULE_STATE_CONFLICT", "CAMPAIGN_STATE_CONFLICT", "SETTING_OUT_OF_RANGE", "SETTING_NOT_EDITABLE", "BILLING_NOT_ENABLED", "PLAN_NOT_PURCHASABLE", "BILLING_BY_INVOICE", "CREDIT_GRANT_TOO_LARGE", "CREDIT_ENTRY_NOT_REVERSIBLE", "TRACKING_NOT_READY", "TEMPLATE_INVALID", "TEMPLATE_NOT_FOUND", "TEMPLATE_VARIABLE_MISSING", "SUPPRESSED", "QUOTA_EXCEEDED", "RATE_LIMITED", "SENDING_PAUSED",
		"MALWARE_DETECTED", "CONTENT_REJECTED", "COMPLIANCE_MISSING", "SPAM_SCORE_TOO_HIGH",
		"UNAVAILABLE", "INTERNAL",
	}
	all := reason.All()
	require.Len(t, all, len(want))
	for i, info := range all {
		assert.Equal(t, want[i], info.Reason, "order follows docs/API.md")
		assert.NotEmpty(t, info.Fix, info.Reason)
		assert.True(t, strings.HasSuffix(info.Fix, "."), "fix for %s is a sentence", info.Reason)
		assert.NotZero(t, info.HTTPStatus)
		assert.NotZero(t, info.Code)
		assert.Len(t, info.SMTP.Enhanced, 5)
		assert.Equal(t, info.SMTP.Code/100, int(info.SMTP.Enhanced[0]-'0'), "%s class matches", info.Reason)
		assert.Equal(t, info.Retryable, info.SMTP.Temporary(), "%s retryable iff SMTP 4xx", info.Reason)
		assert.True(t, info.Reason.Valid())
		assert.Equal(t, string(info.Reason), info.Reason.String())
	}

	all[0].Fix = "mutated"
	assert.NotEqual(t, "mutated", reason.All()[0].Fix, "All returns a copy")
}

func TestDocumentedMappings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		r        reason.Reason
		http     int
		smtp     int
		enhanced string
		code     connect.Code
	}{
		{reason.Unauthenticated, 401, 535, "5.7.8", connect.CodeUnauthenticated},
		{reason.UnauthorizedScope, 403, 550, "5.7.1", connect.CodePermissionDenied},
		{reason.InvalidArgument, 400, 501, "5.5.4", connect.CodeInvalidArgument},
		{reason.InvalidRecipient, 400, 550, "5.1.3", connect.CodeInvalidArgument},
		{reason.MessageTooLarge, 413, 552, "5.3.4", connect.CodeInvalidArgument},
		{reason.NotFound, 404, 554, "5.0.0", connect.CodeNotFound},
		{reason.AlreadyExists, 409, 554, "5.0.0", connect.CodeAlreadyExists},
		{reason.IdempotencyConflict, 409, 554, "5.0.0", connect.CodeAborted},
		{reason.DomainNotVerified, 422, 550, "5.7.1", connect.CodeFailedPrecondition},
		{reason.DomainNotAligned, 422, 550, "5.7.1", connect.CodeFailedPrecondition},
		{reason.DomainInUse, 409, 554, "5.0.0", connect.CodeFailedPrecondition},
		{reason.DomainAlreadyVerified, 409, 554, "5.0.0", connect.CodeFailedPrecondition},
		{reason.DisputeState, 409, 554, "5.0.0", connect.CodeFailedPrecondition},
		{reason.LeaseStale, 409, 554, "5.0.0", connect.CodeAborted},
		{reason.ScheduleState, 409, 554, "5.0.0", connect.CodeFailedPrecondition},
		{reason.CampaignState, 409, 554, "5.0.0", connect.CodeFailedPrecondition},
		{reason.TrackingNotReady, 422, 550, "5.7.1", connect.CodeFailedPrecondition},
		{reason.TemplateInvalid, 422, 501, "5.5.4", connect.CodeInvalidArgument},
		{reason.TemplateNotFound, 404, 554, "5.0.0", connect.CodeNotFound},
		{reason.TemplateVariableMissing, 422, 501, "5.5.4", connect.CodeInvalidArgument},
		{reason.Suppressed, 422, 550, "5.7.1", connect.CodeFailedPrecondition},
		{reason.QuotaExceeded, 429, 451, "4.7.1", connect.CodeResourceExhausted},
		{reason.RateLimited, 429, 451, "4.7.1", connect.CodeResourceExhausted},
		{reason.SendingPaused, 429, 451, "4.7.1", connect.CodeResourceExhausted},
		{reason.MalwareDetected, 422, 554, "5.7.1", connect.CodeFailedPrecondition},
		{reason.ContentRejected, 422, 550, "5.7.1", connect.CodeFailedPrecondition},
		{reason.ComplianceMissing, 422, 550, "5.7.1", connect.CodeFailedPrecondition},
		{reason.SpamScoreTooHigh, 422, 550, "5.7.1", connect.CodeFailedPrecondition},
		{reason.Unavailable, 503, 451, "4.3.0", connect.CodeUnavailable},
		{reason.Internal, 500, 451, "4.3.0", connect.CodeInternal},
	}
	for _, tc := range cases {
		t.Run(string(tc.r), func(t *testing.T) {
			t.Parallel()
			info, ok := reason.Lookup(tc.r)
			require.True(t, ok)
			assert.Equal(t, tc.http, info.HTTPStatus)
			assert.Equal(t, tc.smtp, info.SMTP.Code)
			assert.Equal(t, tc.enhanced, info.SMTP.Enhanced)
			assert.Equal(t, tc.code, info.Code)
			assert.Equal(t, info, tc.r.Info())
		})
	}
}

func TestLookupAndParseUnknown(t *testing.T) {
	t.Parallel()
	_, ok := reason.Lookup("NOPE")
	assert.False(t, ok)
	_, ok = reason.Parse("NOPE")
	assert.False(t, ok)
	assert.False(t, reason.Reason("NOPE").Valid())
	assert.Equal(t, reason.Internal, reason.MustInfo("NOPE").Reason)

	r, ok := reason.Parse("SUPPRESSED")
	assert.True(t, ok)
	assert.Equal(t, reason.Suppressed, r)
}

func TestNewErrorRoundTrip(t *testing.T) {
	t.Parallel()
	meta := map[string]string{"field": "from"}
	cerr := reason.NewError(reason.DomainNotAligned, "sender domain is not verified", meta)
	meta["field"] = "mutated"

	assert.Equal(t, connect.CodeFailedPrecondition, cerr.Code())
	assert.Equal(t, "sender domain is not verified", cerr.Message())
	require.Len(t, cerr.Details(), 1)
	v, err := cerr.Details()[0].Value()
	require.NoError(t, err)
	info, ok := v.(*errdetails.ErrorInfo)
	require.True(t, ok)
	assert.Equal(t, "DOMAIN_NOT_ALIGNED", info.GetReason())
	assert.Equal(t, "concord.dev", info.GetDomain())
	assert.Equal(t, map[string]string{"field": "from"}, info.GetMetadata(), "metadata is copied")

	wrapped := fmt.Errorf("calling core: %w", cerr)
	r, gotMeta, ok := reason.FromError(wrapped)
	assert.True(t, ok)
	assert.Equal(t, reason.DomainNotAligned, r)
	assert.Equal(t, "from", gotMeta["field"])
}

func TestNewErrorDefaults(t *testing.T) {
	t.Parallel()
	cerr := reason.Errorf(reason.RateLimited, "")
	assert.Equal(t, connect.CodeResourceExhausted, cerr.Code())
	assert.Equal(t, reason.MustInfo(reason.RateLimited).Fix, cerr.Message())

	unknown := reason.Errorf("MADE_UP", "x")
	assert.Equal(t, connect.CodeInternal, unknown.Code())
	r, _, ok := reason.FromError(unknown)
	assert.True(t, ok)
	assert.Equal(t, reason.Internal, r)
}

func TestFromErrorFallbacks(t *testing.T) {
	t.Parallel()

	_, _, ok := reason.FromError(nil)
	assert.False(t, ok)
	_, _, ok = reason.FromError(errors.New("plain"))
	assert.False(t, ok)

	// Connect error without details: derived from the code.
	code, meta, ok := reason.FromError(connect.NewError(connect.CodeNotFound, errors.New("x")))
	assert.True(t, ok)
	assert.Equal(t, reason.NotFound, code)
	assert.Nil(t, meta)

	// Foreign domain and unknown reasons are ignored.
	cerr := connect.NewError(connect.CodePermissionDenied, errors.New("x"))
	for _, ei := range []*errdetails.ErrorInfo{
		{Reason: "SUPPRESSED", Domain: "example.com"},
		{Reason: "NOT_A_REASON", Domain: reason.Domain},
	} {
		d, err := connect.NewErrorDetail(ei)
		require.NoError(t, err)
		cerr.AddDetail(d)
	}
	other, err := connect.NewErrorDetail(&errdetails.RetryInfo{})
	require.NoError(t, err)
	cerr.AddDetail(other)
	code, _, ok = reason.FromError(cerr)
	assert.True(t, ok)
	assert.Equal(t, reason.UnauthorizedScope, code)
}

func TestCodeFromConnect(t *testing.T) {
	t.Parallel()
	cases := map[connect.Code]reason.Reason{
		connect.CodeUnauthenticated:    reason.Unauthenticated,
		connect.CodePermissionDenied:   reason.UnauthorizedScope,
		connect.CodeInvalidArgument:    reason.InvalidArgument,
		connect.CodeOutOfRange:         reason.InvalidArgument,
		connect.CodeNotFound:           reason.NotFound,
		connect.CodeAlreadyExists:      reason.AlreadyExists,
		connect.CodeAborted:            reason.IdempotencyConflict,
		connect.CodeResourceExhausted:  reason.RateLimited,
		connect.CodeUnavailable:        reason.Unavailable,
		connect.CodeDeadlineExceeded:   reason.Unavailable,
		connect.CodeCanceled:           reason.Unavailable,
		connect.CodeInternal:           reason.Internal,
		connect.CodeUnknown:            reason.Internal,
		connect.CodeFailedPrecondition: reason.Internal,
		connect.CodeUnimplemented:      reason.Internal,
		connect.CodeDataLoss:           reason.Internal,
	}
	for code, want := range cases {
		assert.Equal(t, want, reason.CodeFromConnect(code), code.String())
	}
}
