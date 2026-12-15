// Package mjmlwasm is the ports.MJMLCompiler driver that runs the reference
// MJML 4 compiler (the npm package "mjml") as WebAssembly inside the Mail
// Core process, through github.com/Boostport/mjml-go and the pure-Go wazero
// runtime. There is no cgo, no Node.js and no child process (ADR-007,
// addendum "MJML engine").
//
// The module is compiled once when the package is first imported, which
// costs a second or so of start-up and a few tens of megabytes of memory;
// only cmd/core imports it.
//
// The engine runs untrusted markup, so Compile bounds what it accepts and
// how long a caller waits: the source size, the element nesting, the number
// of compilations in flight and the time of each. MJML cannot read files
// here (the WebAssembly module has no file system), and mj-include is
// refused up front all the same.
package mjmlwasm

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	mjml "github.com/Boostport/mjml-go"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Options tunes a Compiler; zero fields take the defaults.
type Options struct {
	// MaxSourceBytes bounds the MJML document (default 256 KiB).
	MaxSourceBytes int
	// MaxDepth bounds element nesting (default 40; real documents nest
	// about 10 deep).
	MaxDepth int
	// MaxConcurrent bounds the compilations running at once (default 4);
	// further callers wait for a slot until their context ends.
	MaxConcurrent int
	// Timeout bounds one compilation (default 5 s).
	Timeout time.Duration
}

// Compiler implements ports.MJMLCompiler. It is safe for concurrent use.
type Compiler struct {
	opts  Options
	slots chan struct{}
}

var _ ports.MJMLCompiler = (*Compiler)(nil)

// New returns a Compiler.
func New(opts Options) *Compiler {
	if opts.MaxSourceBytes <= 0 {
		opts.MaxSourceBytes = 256 << 10
	}
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = 40
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 4
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Second
	}
	return &Compiler{opts: opts, slots: make(chan struct{}, opts.MaxConcurrent)}
}

// markupTag finds the opening and closing tags of an MJML document.
var markupTag = regexp.MustCompile(`<(/?)([A-Za-z][A-Za-z0-9-]*)[^<>]*?(/?)>`)

// check applies the static rules before the engine sees the source.
func (c *Compiler) check(source string) error {
	if strings.TrimSpace(source) == "" {
		return model.Invalid("mjml", "the MJML document is empty")
	}
	if len(source) > c.opts.MaxSourceBytes {
		return model.Invalid("mjml", fmt.Sprintf("the MJML document may be at most %d bytes", c.opts.MaxSourceBytes))
	}
	if strings.Contains(strings.ToLower(source), "<mj-include") {
		return model.Invalid("mjml", "mj-include is not available: put the whole document in the template")
	}
	depth := 0
	for _, tag := range markupTag.FindAllStringSubmatch(source, -1) {
		switch {
		case tag[1] == "/":
			depth = max(depth-1, 0)
		case tag[3] != "/":
			depth++
			if depth > c.opts.MaxDepth {
				return model.Invalid("mjml", fmt.Sprintf("elements may be nested at most %d deep", c.opts.MaxDepth))
			}
		}
	}
	return nil
}

// Compile implements ports.MJMLCompiler.
func (c *Compiler) Compile(ctx context.Context, source string) (string, error) {
	if err := c.check(source); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	select {
	case c.slots <- struct{}{}:
	case <-ctx.Done():
		return "", fmt.Errorf("mjmlwasm: waiting for a compiler slot: %w", model.ErrUnavailable)
	}
	type result struct {
		html string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// The slot is held until the engine returns, even when the caller
		// gave up: a stuck compilation keeps counting against the limit
		// instead of piling up unbounded work.
		defer func() { <-c.slots }()
		defer func() {
			if recovered := recover(); recovered != nil {
				done <- result{err: fmt.Errorf("mjmlwasm: the engine panicked: %w", model.ErrUnavailable)}
			}
		}()
		html, err := mjml.ToHTML(ctx, source, mjml.WithValidationLevel(mjml.Strict))
		done <- result{html: html, err: err}
	}()
	select {
	case out := <-done:
		return interpret(out.html, out.err)
	case <-ctx.Done():
		return "", fmt.Errorf("mjmlwasm: compiling took longer than %s: %w", c.opts.Timeout, model.ErrUnavailable)
	}
}

// interpret maps the engine's outcome to the port's errors.
func interpret(html string, err error) (string, error) {
	if err == nil {
		return html, nil
	}
	var markup mjml.Error
	if errors.As(err, &markup) {
		return "", model.Invalid("mjml", markup.Error())
	}
	return "", fmt.Errorf("mjmlwasm: %w: %w", model.ErrUnavailable, err)
}
