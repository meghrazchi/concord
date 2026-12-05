package model

// Pagination limits shared by every list (docs/API.md §2).
const (
	DefaultPageSize = 50
	MaxPageSize     = 100
)

// PageRequest asks for one page of a list.
type PageRequest struct {
	// Size is the maximum number of items; <= 0 means DefaultPageSize and
	// values above MaxPageSize are clamped.
	Size int
	// Cursor is the opaque NextCursor of a previous page; empty for the first
	// page. An unparsable cursor yields ErrInvalid.
	Cursor string
}

// Limit returns the effective page size.
func (p PageRequest) Limit() int {
	switch {
	case p.Size <= 0:
		return DefaultPageSize
	case p.Size > MaxPageSize:
		return MaxPageSize
	default:
		return p.Size
	}
}

// Page is one page of results.
type Page[T any] struct {
	// Items are the results in list order.
	Items []T
	// NextCursor continues the list; empty on the last page.
	NextCursor string
}
