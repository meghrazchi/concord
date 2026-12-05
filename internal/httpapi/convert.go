package httpapi

import (
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// enumName renders a proto enum as its lower-case wire name: the enum's own
// name with its type prefix removed, for example
// DOMAIN_STATUS_DEGRADED_DNS -> degraded_dns. Unspecified values yield "".
func enumName(name, prefix string) string {
	s := strings.TrimPrefix(name, prefix)
	if strings.HasSuffix(s, "UNSPECIFIED") {
		return ""
	}
	return strings.ToLower(s)
}

// rfc3339 formats a timestamp, or returns nil when it is unset.
func rfc3339(ts *timestamppb.Timestamp) *string {
	if ts == nil || (ts.GetSeconds() == 0 && ts.GetNanos() == 0) {
		return nil
	}
	s := ts.AsTime().UTC().Format(time.RFC3339Nano)
	return &s
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func streamName(s corev1.Stream) string {
	if n := enumName(s.String(), "STREAM_"); n != "" {
		return n
	}
	return "all"
}

func parseStream(s string) (corev1.Stream, bool) {
	switch s {
	case "":
		return corev1.Stream_STREAM_UNSPECIFIED, true
	case "transactional":
		return corev1.Stream_STREAM_TRANSACTIONAL, true
	case "marketing":
		return corev1.Stream_STREAM_MARKETING, true
	}
	return 0, false
}

// page is the list envelope: {data, next_cursor}.
type page[T any] struct {
	Data       []T     `json:"data"`
	NextCursor *string `json:"next_cursor"`
}

func newPage[T any](data []T, next string) page[T] {
	if data == nil {
		data = []T{}
	}
	return page[T]{Data: data, NextCursor: nonEmpty(next)}
}

func mapSlice[S, T any](in []S, f func(S) T) []T {
	out := make([]T, 0, len(in))
	for _, v := range in {
		out = append(out, f(v))
	}
	return out
}
