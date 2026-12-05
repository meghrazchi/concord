package postgres

import (
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Prefixed model IDs ("org_…", "key_…") are stored as UUID columns: the
// prefix is implied by the column, the 26 Crockford characters encode the
// 16 bytes (model.UUID).

func fromModel(u model.UUID, err error) (uuid.UUID, error) {
	if err != nil {
		return uuid.Nil, err
	}
	return uuid.UUID(u), nil
}

// orgUUID parses an organization ID; empty is ErrInvalid.
func orgUUID(id model.OrgID) (uuid.UUID, error) { return fromModel(id.UUID()) }

// orgParam is the org_id query argument of a tenant-scoped call. An empty
// orgID becomes the nil UUID, which matches no row (the transaction then has
// no tenant either, so row-level security hides every tenant row).
func orgParam(id model.OrgID) (uuid.UUID, error) {
	if id == "" {
		return uuid.Nil, nil
	}
	return orgUUID(id)
}

// optionalUUID converts an optional ID: empty is NULL.
func optionalUUID[T ~string](id T, parse func(T) (model.UUID, error)) (*uuid.UUID, error) {
	if id == "" {
		return nil, nil //nolint:nilnil // NULL column: no ID and no error
	}
	u, err := fromModel(parse(id))
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func toOrgID(u uuid.UUID) model.OrgID { return model.NewOrgID(model.UUID(u)) }

func toOptionalOrgID(u *uuid.UUID) model.OrgID {
	if u == nil {
		return ""
	}
	return toOrgID(*u)
}

func toOptionalDomainID(u *uuid.UUID) model.DomainID {
	if u == nil {
		return ""
	}
	return model.NewDomainID(model.UUID(*u))
}

func toOptionalCredentialID(u *uuid.UUID) model.CredentialID {
	if u == nil {
		return ""
	}
	return model.NewCredentialID(model.UUID(*u))
}

// utc normalizes a time read from PostgreSQL (pgx returns local time).
func utc(t time.Time) time.Time { return t.UTC() }

// optionalTime maps a nullable column: NULL is the zero time.
func optionalTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

// nullTime maps the zero time to NULL.
func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// nullString maps "" to NULL.
func nullString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// nullCode maps 0 (no SMTP reply) to NULL.
func nullCode(c int) *int64 {
	if c == 0 {
		return nil
	}
	v := int64(c)
	return &v
}

func derefCode(c *int64) int {
	if c == nil {
		return 0
	}
	return int(*c)
}

// requireTime reports ErrInvalid for a zero timestamp: lists are keyset-paged
// on these timestamps (ports contract).
func requireTime(field string, t time.Time) error {
	if t.IsZero() {
		return model.Invalid(field, "must be set")
	}
	return nil
}

// ---- keyset cursors ----

// Bounds used instead of a cursor on the first page. PostgreSQL timestamptz
// spans 4713 BC to 294276 AD, so every stored time lies strictly between.
var (
	firstPageBefore   = time.Date(100000, 1, 1, 0, 0, 0, 0, time.UTC)
	firstPageAfter    = time.Date(-4000, 1, 1, 0, 0, 0, 0, time.UTC)
	firstPageBeforeID = uuid.Max
	firstPageAfterID  = uuid.Nil
)

// cursor is a keyset position: the (time, id) of the last item of a page.
type cursor struct {
	at time.Time
	id uuid.UUID
}

// encodeCursor encodes c losslessly: PostgreSQL keeps microseconds, and Unix
// microseconds of every representable timestamptz fit in an int64.
func encodeCursor(c cursor) string {
	raw := strconv.FormatInt(c.at.UnixMicro(), 10) + "." + hex.EncodeToString(c.id[:])
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeCursor parses a cursor from encodeCursor; anything else is
// ErrInvalid.
func decodeCursor(s string) (cursor, error) {
	bad := model.Invalid("page_token", "malformed cursor")
	if len(s) > 128 {
		return cursor{}, bad
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return cursor{}, bad
	}
	micros, idHex, ok := strings.Cut(string(raw), ".")
	if !ok || len(idHex) != 2*len(uuid.UUID{}) {
		return cursor{}, bad
	}
	us, err := strconv.ParseInt(micros, 10, 64)
	if err != nil {
		return cursor{}, bad
	}
	var c cursor
	if _, err := hex.Decode(c.id[:], []byte(idHex)); err != nil {
		return cursor{}, bad
	}
	c.at = time.UnixMicro(us).UTC()
	return c, nil
}

// pageStart returns the keyset bound of a page: the cursor's position, or
// the first-page bound for the list direction.
func pageStart(page model.PageRequest, desc bool) (cursor, error) {
	if page.Cursor != "" {
		return decodeCursor(page.Cursor)
	}
	if desc {
		return cursor{at: firstPageBefore, id: firstPageBeforeID}, nil
	}
	return cursor{at: firstPageAfter, id: firstPageAfterID}, nil
}

// pageLimit is the row limit of a list query: one more than the page size,
// to detect a next page.
func pageLimit(page model.PageRequest) int32 { return int32(page.Limit()) + 1 } //nolint:gosec // G115: Limit() <= model.MaxPageSize

// finishPage trims rows fetched with pageLimit to the page size, converts
// them, and sets NextCursor when more rows exist.
func finishPage[R, T any](rows []R, page model.PageRequest, key func(R) cursor, conv func(R) T) model.Page[T] {
	limit := page.Limit()
	out := model.Page[T]{Items: make([]T, 0, min(len(rows), limit))}
	for i := range min(len(rows), limit) {
		out.Items = append(out.Items, conv(rows[i]))
	}
	if len(rows) > limit {
		out.NextCursor = encodeCursor(key(rows[limit-1]))
	}
	return out
}
