package rulecheck

import (
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// DefaultBuckets are the OpenTelemetry SDK's default explicit histogram
// boundaries. A histogram created without
// metric.WithExplicitBucketBoundaries exports exactly these "le" values
// (plus +Inf), whatever its unit.
var DefaultBuckets = []float64{0, 5, 10, 25, 50, 75, 100, 250, 500, 750, 1000, 2500, 5000, 7500, 10000}

// Central bucket boundaries: internal/platform/telemetry/views.go gives every
// histogram with unit "s", "ms" or "By" that passes no boundaries of its own
// the boundaries of these variables (telemetry.BucketsForUnit; "ms" is the
// seconds times 1000). LoadCentralBuckets reads them from that file, so the
// check and the code cannot disagree.
const (
	centralSecondsVar = "durationSeconds"
	centralBytesVar   = "sizeBytes"
)

// LoadCentralBuckets parses the Go file that declares the central histogram
// boundaries and returns them by unit. It fails when a variable is missing
// or holds anything but constant numbers.
func LoadCentralBuckets(path string) (map[string][]float64, error) {
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	vars := map[string][]float64{}
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if (name.Name != centralSecondsVar && name.Name != centralBytesVar) || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.CompositeLit)
				if !ok {
					return nil, fmt.Errorf("%s: %s is not a slice literal", path, name.Name)
				}
				for _, elt := range lit.Elts {
					v, ok := constFloat(elt)
					if !ok {
						return nil, fmt.Errorf("%s: %s holds a non-constant boundary", path, name.Name)
					}
					vars[name.Name] = append(vars[name.Name], v)
				}
			}
		}
	}
	seconds, bytes := vars[centralSecondsVar], vars[centralBytesVar]
	if len(seconds) == 0 || len(bytes) == 0 {
		return nil, fmt.Errorf("%s: declares no %s and %s boundaries", path, centralSecondsVar, centralBytesVar)
	}
	ms := make([]float64, len(seconds))
	for i, v := range seconds {
		ms[i] = v * 1000
	}
	return map[string][]float64{"s": seconds, "ms": ms, "By": bytes}, nil
}

// constFloat evaluates a constant numeric expression (literals, parentheses,
// unary minus and binary operators such as 1 << 20).
func constFloat(e ast.Expr) (float64, bool) {
	v, err := constValue(e)
	if err != nil {
		return 0, false
	}
	f, _ := constant.Float64Val(constant.ToFloat(v))
	return f, v.Kind() == constant.Int || v.Kind() == constant.Float
}

var errNotConstant = errors.New("not a constant expression")

func constValue(e ast.Expr) (constant.Value, error) {
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind != token.INT && e.Kind != token.FLOAT {
			return nil, errNotConstant
		}
		return constant.MakeFromLiteral(e.Value, e.Kind, 0), nil
	case *ast.ParenExpr:
		return constValue(e.X)
	case *ast.UnaryExpr:
		x, err := constValue(e.X)
		if err != nil || (e.Op != token.SUB && e.Op != token.ADD) {
			return nil, errNotConstant
		}
		return constant.UnaryOp(e.Op, x, 0), nil
	case *ast.BinaryExpr:
		x, err := constValue(e.X)
		if err != nil {
			return nil, err
		}
		y, err := constValue(e.Y)
		if err != nil {
			return nil, err
		}
		switch e.Op {
		case token.SHL, token.SHR:
			n, ok := constant.Uint64Val(y)
			if !ok || n > 63 {
				return nil, errNotConstant
			}
			return constant.Shift(x, e.Op, uint(n)), nil
		case token.ADD, token.SUB, token.MUL, token.QUO:
			return constant.BinaryOp(x, e.Op, y), nil
		}
	}
	return nil, errNotConstant
}

// library is an instrumentation library whose instruments Concord's binaries
// export once the code calls its constructor (Package.Func).
type library struct {
	pkg, fn     string
	instruments []Instrument // Buckets nil: the central buckets of the unit, else DefaultBuckets
}

// semconvHTTPDuration are the boundaries otelhttp passes for
// http.server.request.duration (semantic-convention advice), which win over
// the central buckets.
var semconvHTTPDuration = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}

// libraries are the instrumentation libraries internal/platform/telemetry
// installs: otelhttp on every public HTTP server and otelconnect on every
// ConnectRPC server and client (verified against their exported series in
// internal/platform/telemetry's tests).
var libraries = []library{
	{pkg: "otelhttp", fn: "NewHandler", instruments: []Instrument{
		{Name: "http.server.request.duration", Kind: KindHistogram, Unit: "s", Buckets: semconvHTTPDuration},
		{Name: "http.server.request.body.size", Kind: KindHistogram, Unit: "By"},
		{Name: "http.server.response.body.size", Kind: KindHistogram, Unit: "By"},
	}},
	{pkg: "otelconnect", fn: "NewInterceptor", instruments: rpcInstruments("server", "client")},
}

func rpcInstruments(sides ...string) []Instrument {
	var out []Instrument
	for _, side := range sides {
		out = append(out,
			Instrument{Name: "rpc." + side + ".duration", Kind: KindHistogram, Unit: "ms"},
			Instrument{Name: "rpc." + side + ".request.size", Kind: KindHistogram, Unit: "By"},
			Instrument{Name: "rpc." + side + ".response.size", Kind: KindHistogram, Unit: "By"},
			Instrument{Name: "rpc." + side + ".requests_per_rpc", Kind: KindHistogram, Unit: "1"},
			Instrument{Name: "rpc." + side + ".responses_per_rpc", Kind: KindHistogram, Unit: "1"},
		)
	}
	return out
}

// histogramBuckets returns the boundaries a histogram without its own
// exports: the central buckets of its unit, else the SDK defaults.
func histogramBuckets(central map[string][]float64, unit string) []float64 {
	if b, ok := central[unit]; ok {
		return slices.Clone(b)
	}
	return slices.Clone(DefaultBuckets)
}

// Kind is the kind of an OpenTelemetry instrument.
type Kind int

// Instrument kinds, by how they are exported to Prometheus.
const (
	KindCounter Kind = iota
	KindGauge
	KindHistogram
)

// Instrument is one metric instrument created in the Go code.
type Instrument struct {
	Name    string
	Kind    Kind
	Unit    string
	Buckets []float64 // histograms only
	Pos     string    // file:line of the constructor call
}

// constructors maps OpenTelemetry Meter methods to instrument kinds.
var constructors = map[string]Kind{
	"Int64Counter":                   KindCounter,
	"Float64Counter":                 KindCounter,
	"Int64ObservableCounter":         KindCounter,
	"Float64ObservableCounter":       KindCounter,
	"Int64UpDownCounter":             KindGauge,
	"Float64UpDownCounter":           KindGauge,
	"Int64ObservableUpDownCounter":   KindGauge,
	"Float64ObservableUpDownCounter": KindGauge,
	"Int64Gauge":                     KindGauge,
	"Float64Gauge":                   KindGauge,
	"Int64ObservableGauge":           KindGauge,
	"Float64ObservableGauge":         KindGauge,
	"Int64Histogram":                 KindHistogram,
	"Float64Histogram":               KindHistogram,
}

// Inventory is the set of metric names the Go code exports.
type Inventory struct {
	// Instruments by the name given to the constructor.
	Instruments map[string]Instrument
	// series maps every exported series name (with _total, _bucket, _sum
	// and _count suffixes) to its instrument.
	series map[string]Instrument
}

// Lookup returns the instrument that exports the series name.
func (inv Inventory) Lookup(name string) (Instrument, bool) {
	in, ok := inv.series[name]
	return in, ok
}

// ScanCode parses every non-test Go file under dirs and records each
// instrument created with a literal name: Meter.Int64Counter("name", ...),
// and the instruments of every instrumentation library the code installs
// (otelhttp.NewHandler, otelconnect.NewInterceptor). A histogram without
// literal boundaries gets central[unit] (LoadCentralBuckets), else the SDK
// defaults.
func ScanCode(central map[string][]float64, dirs ...string) (Inventory, error) {
	inv := Inventory{Instruments: map[string]Instrument{}, series: map[string]Instrument{}}
	fset := token.NewFileSet()
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); ok {
					for _, lib := range libraries {
						if lib.pkg == pkg.Name && lib.fn == sel.Sel.Name {
							for _, in := range lib.instruments {
								if in.Buckets == nil {
									in.Buckets = histogramBuckets(central, in.Unit)
								} else {
									in.Buckets = slices.Clone(in.Buckets)
								}
								in.Pos = fset.Position(call.Pos()).String()
								inv.add(in)
							}
						}
					}
				}
				kind, ok := constructors[sel.Sel.Name]
				if !ok || len(call.Args) == 0 {
					return true
				}
				name, ok := stringLit(call.Args[0])
				if !ok {
					return true
				}
				in := Instrument{Name: name, Kind: kind, Pos: fset.Position(call.Pos()).String()}
				for _, opt := range call.Args[1:] {
					optCall, ok := opt.(*ast.CallExpr)
					if !ok {
						continue
					}
					optSel, ok := optCall.Fun.(*ast.SelectorExpr)
					if !ok {
						continue
					}
					switch optSel.Sel.Name {
					case "WithUnit":
						if len(optCall.Args) == 1 {
							in.Unit, _ = stringLit(optCall.Args[0])
						}
					case "WithExplicitBucketBoundaries":
						for _, a := range optCall.Args {
							if v, ok := floatLit(a); ok {
								in.Buckets = append(in.Buckets, v)
							}
						}
					}
				}
				if kind == KindHistogram && in.Buckets == nil {
					in.Buckets = histogramBuckets(central, in.Unit)
				}
				inv.add(in)
				return true
			})
			return nil
		})
		if err != nil {
			return Inventory{}, err
		}
	}
	return inv, nil
}

// add records in under the names the OpenTelemetry Prometheus exporter
// (UnderscoreEscapingWithSuffixes) gives it: characters other than letters,
// digits, _ and : become _, a unit suffix for "s", "ms" and "By" (and
// "_ratio" for a gauge of unit "1") when the name lacks it, and _total for
// counters.
func (inv Inventory) add(in Instrument) {
	inv.Instruments[in.Name] = in
	base := escapeName(in.Name)
	if in.Kind == KindCounter {
		base = strings.TrimSuffix(base, "_total")
	}
	if suffix := unitSuffix(in.Kind, in.Unit); suffix != "" && !strings.HasSuffix(base, "_"+suffix) {
		base += "_" + suffix
	}
	switch in.Kind {
	case KindCounter:
		inv.series[base+"_total"] = in
	case KindGauge:
		inv.series[base] = in
	case KindHistogram:
		for _, s := range []string{"_bucket", "_sum", "_count"} {
			inv.series[base+s] = in
		}
	}
}

func escapeName(name string) string {
	return strings.Map(func(r rune) rune {
		if r == '_' || r == ':' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '_'
	}, name)
}

func unitSuffix(kind Kind, unit string) string {
	switch unit {
	case "s":
		return "seconds"
	case "ms":
		return "milliseconds"
	case "By":
		return "bytes"
	case "1":
		if kind == KindGauge {
			return "ratio"
		}
	}
	return ""
}

func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

func floatLit(e ast.Expr) (float64, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || (lit.Kind != token.FLOAT && lit.Kind != token.INT) {
		return 0, false
	}
	v, err := strconv.ParseFloat(lit.Value, 64)
	return v, err == nil
}
