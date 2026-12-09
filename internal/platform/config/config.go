// Package config loads service configuration from environment variables.
//
// Every variable is prefixed with CONCORD_ (for example CONCORD_LOG_LEVEL).
// Configuration structs use github.com/caarlos0/env/v11 tags without the
// prefix; Load adds it. After parsing, Load calls Validate on the struct (and
// on any nested struct) that implements Validator, so services fail fast at
// boot with an error naming the offending variable.
package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"strings"

	"github.com/caarlos0/env/v11"
)

// Prefix is prepended to every variable name.
const Prefix = "CONCORD_"

// Validator is implemented by configuration structs that check their values
// after parsing. Return *FieldError (or errors joining several) so the
// message names the variable.
type Validator interface {
	Validate() error
}

// FieldError reports an invalid value for one variable.
type FieldError struct {
	// Var is the full variable name, for example "CONCORD_ENV".
	Var string
	// Msg says what is wrong, without echoing secret values.
	Msg string
}

func (e *FieldError) Error() string { return e.Var + ": " + e.Msg }

// Invalid returns a *FieldError for the variable key (without prefix).
func Invalid(key, msg string) error { return &FieldError{Var: Prefix + key, Msg: msg} }

// ErrInvalid is matched (errors.Is) by every error returned by Load.
var ErrInvalid = errors.New("invalid configuration")

type options struct {
	environ  map[string]string
	defaults map[string]string
}

// Option customizes Load.
type Option func(*options)

// WithEnvironment replaces the process environment with env (full variable
// names including the prefix). Intended for tests.
func WithEnvironment(environ map[string]string) Option {
	return func(o *options) { o.environ = maps.Clone(environ) }
}

// WithDefaults supplies per-binary defaults for keys (without prefix) that are
// used when the variable is unset, for example {"SERVICE_NAME": "concord-api"}.
func WithDefaults(defaults map[string]string) Option {
	return func(o *options) {
		if o.defaults == nil {
			o.defaults = map[string]string{}
		}
		maps.Copy(o.defaults, defaults)
	}
}

// Load parses environment variables into target (a pointer to a struct) and
// validates the result. Errors wrap ErrInvalid and name the variables involved.
func Load(target any, opts ...Option) error {
	o := options{}
	for _, opt := range opts {
		opt(&o)
	}
	environ := o.environ
	if environ == nil {
		environ = environMap(os.Environ())
	}
	for k, v := range o.defaults {
		key := Prefix + k
		if _, set := environ[key]; !set {
			environ[key] = v
		}
	}

	err := env.ParseWithOptions(target, env.Options{Prefix: Prefix, Environment: environ})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, describe(target, err))
	}
	if err := validate(reflect.ValueOf(target)); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
}

func environMap(kv []string) map[string]string {
	m := make(map[string]string, len(kv))
	for _, e := range kv {
		if k, v, ok := strings.Cut(e, "="); ok {
			m[k] = v
		}
	}
	return m
}

// validate calls Validate on v and on every nested struct field, depth first,
// and joins the errors.
func validate(value reflect.Value) error {
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return nil
	}
	var errs []error
	for i := range value.NumField() {
		if value.Type().Field(i).IsExported() && isStruct(value.Field(i).Type()) {
			errs = append(errs, validate(value.Field(i)))
		}
	}
	if value.CanAddr() {
		if val, ok := value.Addr().Interface().(Validator); ok {
			if err := val.Validate(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func isStruct(t reflect.Type) bool {
	return t.Kind() == reflect.Struct || (t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct)
}

// describe rewrites env parse errors that only name a Go field so that they
// name the environment variable instead.
func describe(target any, err error) error {
	var agg env.AggregateError
	if !errors.As(err, &agg) {
		return err
	}
	out := make([]error, 0, len(agg.Errors))
	for _, e := range agg.Errors {
		var pe env.ParseError
		if errors.As(e, &pe) {
			vars := varsForField(reflect.TypeOf(target), Prefix, pe.Name)
			if len(vars) > 0 {
				out = append(out, &FieldError{Var: strings.Join(vars, "|"), Msg: "cannot parse value: " + pe.Err.Error()})
				continue
			}
		}
		out = append(out, e)
	}
	return errors.Join(out...)
}

// varsForField returns the variable names bound to struct fields called name.
func varsForField(t reflect.Type, prefix, name string) []string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var vars []string
	for i := range t.NumField() {
		sf := t.Field(i)
		key, _, _ := strings.Cut(sf.Tag.Get("env"), ",")
		if sf.Name == name && key != "" {
			vars = append(vars, prefix+key)
		}
		ft := sf.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && sf.Tag.Get("env") == "" {
			vars = append(vars, varsForField(ft, prefix+sf.Tag.Get("envPrefix"), name)...)
		}
	}
	return vars
}
