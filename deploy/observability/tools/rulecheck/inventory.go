package rulecheck

import (
	"fmt"
	"go/ast"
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
// instrument created with a literal name: Meter.Int64Counter("name", ...).
func ScanCode(dirs ...string) (Inventory, error) {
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
				if !ok || len(call.Args) == 0 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				kind, ok := constructors[sel.Sel.Name]
				if !ok {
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
					in.Buckets = slices.Clone(DefaultBuckets)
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
// (UnderscoreEscapingWithSuffixes) gives it: a unit suffix for "s", "By"
// and "1" when the name lacks it, and _total for counters.
func (inv Inventory) add(in Instrument) {
	inv.Instruments[in.Name] = in
	base := in.Name
	if in.Kind == KindCounter {
		base = strings.TrimSuffix(base, "_total")
	}
	if suffix := unitSuffix(in.Unit); suffix != "" && !strings.HasSuffix(base, "_"+suffix) {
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

func unitSuffix(unit string) string {
	switch unit {
	case "s":
		return "seconds"
	case "ms":
		return "milliseconds"
	case "By":
		return "bytes"
	case "1":
		return "ratio"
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
