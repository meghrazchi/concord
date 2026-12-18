package template

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"regexp"
	"time"

	"github.com/osteele/liquid"
	"github.com/osteele/liquid/filters"
	"github.com/osteele/liquid/render"
)

// Mode says what a rendered part is, which decides how variables are
// written into it.
type Mode int

const (
	// ModeText renders a subject or a plain-text part: variables are
	// written as they are.
	ModeText Mode = iota
	// ModeHTML renders an HTML part: every {{ variable }} is HTML-escaped
	// unless the template applies the safe filter on purpose.
	ModeHTML
)

// Sandbox renders Liquid under Limits. It reads no file (include and
// render are not registered), writes no more than MaxOutputBytes, runs no
// longer than RenderTimeout, and stops at MaxFilterCalls. It is safe for
// concurrent use.
type Sandbox struct {
	limits Limits
}

// NewSandbox returns a Sandbox; zero fields of limits take their defaults.
func NewSandbox(limits Limits) *Sandbox { return &Sandbox{limits: limits.withDefaults()} }

// Limits returns the limits in force.
func (s *Sandbox) Limits() Limits { return s.limits }

// budget is the resources one render may still use. Filters and the output
// writer charge it; once spent, the next charge fails and the render
// stops.
type budget struct {
	ctx      context.Context //nolint:containedctx // scoped to one render
	deadline time.Time
	calls    int
	limits   Limits
	// stopped is the first limit that stopped the render. The engine
	// flattens the errors of filters into text, so the class is kept here.
	stopped error
}

// stop records err as the reason the render ended, unless one is recorded.
func (meter *budget) stop(err error) error {
	if meter.stopped == nil {
		meter.stopped = err
	}
	return meter.stopped
}

func (meter *budget) check() error {
	if err := meter.ctx.Err(); err != nil {
		return meter.stop(fail(ErrLimit, "the render was canceled"))
	}
	if time.Now().After(meter.deadline) {
		return meter.stop(fail(ErrLimit, fmt.Sprintf("rendering took longer than %s", meter.limits.RenderTimeout)))
	}
	return nil
}

// charge counts one filter call.
func (meter *budget) charge() error {
	meter.calls++
	if meter.calls > meter.limits.MaxFilterCalls {
		return meter.stop(fail(ErrLimit, fmt.Sprintf("a render may call at most %d filters", meter.limits.MaxFilterCalls)))
	}
	return meter.check()
}

// vet rejects the value a filter built when it is too large.
func (meter *budget) vet(value any) error {
	switch v := value.(type) {
	case string:
		if len(v) > meter.limits.MaxOutputBytes {
			return meter.stop(fail(ErrLimit, fmt.Sprintf("a filter built a string longer than %d bytes", meter.limits.MaxOutputBytes)))
		}
	case []any:
		if len(v) > meter.limits.MaxCollectionItems {
			return meter.stop(fail(ErrLimit, fmt.Sprintf("a filter built a list of more than %d items", meter.limits.MaxCollectionItems)))
		}
	case []string:
		if len(v) > meter.limits.MaxCollectionItems {
			return meter.stop(fail(ErrLimit, fmt.Sprintf("a filter built a list of more than %d items", meter.limits.MaxCollectionItems)))
		}
	}
	return nil
}

// limitedWriter is the output of a render.
type limitedWriter struct {
	buffer bytes.Buffer
	budget *budget
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.buffer.Len()+len(p) > w.budget.limits.MaxOutputBytes {
		return 0, w.budget.stop(fail(ErrLimit, fmt.Sprintf("the output exceeds %d bytes", w.budget.limits.MaxOutputBytes)))
	}
	if err := w.budget.check(); err != nil {
		return 0, err
	}
	written, err := w.buffer.Write(p)
	if err != nil {
		return written, fail(ErrRender, "the output could not be written")
	}
	return written, nil
}

// collector gathers the standard filters so they can be wrapped.
type collector map[string]any

func (c collector) AddFilter(name string, fn any) { c[name] = fn }

var errorType = reflect.TypeFor[error]()

// guard wraps a filter so each call is charged to meter and each result is
// vetted. The wrapper has the signature of fn plus a trailing error result
// (or fn's own), which the engine accepts.
func guard(fn any, meter *budget) any {
	original := reflect.ValueOf(fn)
	kind := original.Type()
	if kind.Kind() != reflect.Func || kind.NumOut() < 1 || kind.NumOut() > 2 {
		return fn
	}
	inputs := make([]reflect.Type, kind.NumIn())
	for i := range inputs {
		inputs[i] = kind.In(i)
	}
	wrapped := reflect.FuncOf(inputs, []reflect.Type{kind.Out(0), errorType}, kind.IsVariadic())
	return reflect.MakeFunc(wrapped, func(args []reflect.Value) []reflect.Value {
		result := func(value reflect.Value, err error) []reflect.Value {
			errValue := reflect.Zero(errorType)
			if err != nil {
				errValue = reflect.ValueOf(&err).Elem()
			}
			return []reflect.Value{value, errValue}
		}
		if err := meter.charge(); err != nil {
			return result(reflect.Zero(kind.Out(0)), err)
		}
		var out []reflect.Value
		if kind.IsVariadic() {
			out = original.CallSlice(args)
		} else {
			out = original.Call(args)
		}
		var err error
		if kind.NumOut() == 2 && !out[1].IsNil() {
			if filterErr, isError := out[1].Interface().(error); isError {
				err = filterErr
			}
		}
		if err == nil {
			err = meter.vet(out[0].Interface())
		}
		return result(out[0], err)
	}).Interface()
}

// engine builds the Liquid engine of one render: the standard tags without
// include and render, the standard filters behind guard, and HTML
// auto-escaping in ModeHTML.
func (s *Sandbox) engine(meter *budget, mode Mode) *liquid.Engine {
	engine := liquid.NewEngine()
	engine.UnregisterTag("include")
	engine.UnregisterTag("render")
	standard := collector{}
	filters.AddStandardFilters(standard)
	for name, fn := range standard {
		engine.RegisterFilter(name, guard(fn, meter))
	}
	if mode == ModeHTML {
		// Output is escaped once, by the engine: the escape filters would
		// escape it twice.
		engine.RegisterFilter("escape", func(s string) string { return s })
		engine.RegisterFilter("escape_once", func(s string) string { return s })
		engine.SetAutoEscapeReplacer(render.HtmlEscaper)
	}
	return engine
}

// Check reports whether source is valid Liquid under the static rules of
// the sandbox. It renders nothing.
func (s *Sandbox) Check(source string) error {
	if _, err := analyze(source, s.limits); err != nil {
		return err
	}
	meter := &budget{ctx: context.Background(), deadline: time.Now().Add(s.limits.RenderTimeout), limits: s.limits}
	if _, err := s.engine(meter, ModeText).ParseTemplate([]byte(source)); err != nil {
		return fail(ErrSyntax, syntaxMessage(err))
	}
	return nil
}

// Render renders source with variables. It returns ErrSyntax for a source
// that does not parse, ErrLimit when a limit stops the render, ErrRender
// when Liquid fails (a filter given a wrong argument), and never panics.
func (s *Sandbox) Render(ctx context.Context, source string, variables map[string]any, mode Mode) (out string, err error) {
	if _, err := analyze(source, s.limits); err != nil {
		return "", err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			out, err = "", fail(ErrRender, "the template could not be rendered")
		}
	}()
	meter := &budget{ctx: ctx, deadline: time.Now().Add(s.limits.RenderTimeout), limits: s.limits}
	parsed, parseErr := s.engine(meter, mode).ParseTemplate([]byte(source))
	if parseErr != nil {
		return "", fail(ErrSyntax, syntaxMessage(parseErr))
	}
	writer := &limitedWriter{budget: meter}
	if renderErr := parsed.FRender(writer, liquid.Bindings(variables)); renderErr != nil {
		if meter.stopped != nil {
			return "", meter.stopped
		}
		return "", fail(ErrRender, syntaxMessage(renderErr))
	}
	return writer.buffer.String(), nil
}

var sourceLocation = regexp.MustCompile(`\s*\(file:[^)]*\)|\bin\s+\S+\.liquid\b`)

// syntaxMessage is the engine's message without file paths.
func syntaxMessage(err error) string {
	return sourceLocation.ReplaceAllString(err.Error(), "")
}
