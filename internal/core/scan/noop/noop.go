// Package noop is a ports.Scanner that reports every message clean. It is
// for local development and tests (CONCORD_SCAN_DRIVER=noop) and must not be
// used in production.
package noop

import (
	"context"
	"fmt"
	"io"

	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name.
const Name = "noop"

// Scanner reports every message clean after reading it.
type Scanner struct{}

var _ ports.Scanner = Scanner{}

// New returns a no-op scanner.
func New() Scanner { return Scanner{} }

// Scan drains r and returns a clean verdict.
func (Scanner) Scan(ctx context.Context, r io.Reader) (ports.ScanResult, error) {
	if err := ctx.Err(); err != nil {
		return ports.ScanResult{}, fmt.Errorf("noop scan: %w", err)
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		return ports.ScanResult{}, fmt.Errorf("noop scan: reading content: %w", err)
	}
	return ports.ScanResult{Clean: true}, nil
}
