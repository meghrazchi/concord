package template

import (
	"errors"
	"strings"
)

// Failure classes of the sandbox. Every error the package returns for a
// template or its variables wraps one of them, so callers can tell the
// author's mistake (the template does not compile) from the sender's
// (the variables do not fit) and from a limit.
var (
	// ErrSyntax: the source does not parse (MJML or Liquid) or uses a
	// construct the sandbox forbids.
	ErrSyntax = errors.New("template: invalid source")
	// ErrLimit: a source, a variable or a render exceeded a Limits field.
	ErrLimit = errors.New("template: limit exceeded")
	// ErrVariables: the variables are malformed.
	ErrVariables = errors.New("template: invalid variables")
	// ErrUnsafeContent: the rendered HTML links to a scheme that runs code.
	ErrUnsafeContent = errors.New("template: unsafe content")
	// ErrRender: Liquid failed while rendering (a bad filter argument, for
	// example).
	ErrRender = errors.New("template: render failed")
)

// failure is an error of one class with a message safe to show the caller.
type failure struct {
	class error
	msg   string
}

func (f *failure) Error() string { return f.msg }
func (f *failure) Unwrap() error { return f.class }

func fail(class error, msg string) error { return &failure{class: class, msg: msg} }

// Message returns the caller-facing text of an error returned by this
// package: the failure's message without the "template:" prefix.
func Message(err error) string {
	var f *failure
	if errors.As(err, &f) {
		return f.msg
	}
	return strings.TrimPrefix(err.Error(), "template: ")
}

// inPart names the part of a message (subject, html, text) an error came
// from, keeping its class.
func inPart(part string, err error) error {
	var f *failure
	if errors.As(err, &f) {
		return fail(f.class, part+": "+f.msg)
	}
	return err
}
