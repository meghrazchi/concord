package template

import "time"

// Limits bound what one template or one render may cost. They are the
// sandbox of docs/THREAT_MODEL.md: template source is written by a tenant
// and the variables of a send come from that tenant's customers or systems,
// so neither may exhaust the core's CPU or memory.
type Limits struct {
	// MaxSourceBytes bounds each source (subject, MJML or HTML, text).
	MaxSourceBytes int
	// MaxOutputBytes bounds each rendered part, and any string a filter
	// builds while rendering (the "append" doubling attack).
	MaxOutputBytes int
	// MaxVariablesBytes bounds the JSON encoding of the variables of one
	// render, like the 16 KB cap of contact attributes.
	MaxVariablesBytes int
	// MaxVariableDepth bounds how deep variables nest.
	MaxVariableDepth int
	// MaxCollectionItems bounds every array: a variable, a literal range
	// and the result of a filter such as "split".
	MaxCollectionItems int
	// MaxLoopNesting bounds nested {% for %} and {% tablerow %} blocks.
	MaxLoopNesting int
	// MaxFilterCalls bounds the filter calls of one render.
	MaxFilterCalls int
	// RenderTimeout bounds one render.
	RenderTimeout time.Duration
}

// DefaultLimits returns the limits the core runs with.
func DefaultLimits() Limits {
	return Limits{
		MaxSourceBytes:     256 << 10,
		MaxOutputBytes:     1 << 20,
		MaxVariablesBytes:  16 << 10,
		MaxVariableDepth:   8,
		MaxCollectionItems: 500,
		MaxLoopNesting:     2,
		MaxFilterCalls:     50_000,
		RenderTimeout:      2 * time.Second,
	}
}

// withDefaults fills the zero fields of l from DefaultLimits.
func (l Limits) withDefaults() Limits {
	defaults := DefaultLimits()
	if l.MaxSourceBytes <= 0 {
		l.MaxSourceBytes = defaults.MaxSourceBytes
	}
	if l.MaxOutputBytes <= 0 {
		l.MaxOutputBytes = defaults.MaxOutputBytes
	}
	if l.MaxVariablesBytes <= 0 {
		l.MaxVariablesBytes = defaults.MaxVariablesBytes
	}
	if l.MaxVariableDepth <= 0 {
		l.MaxVariableDepth = defaults.MaxVariableDepth
	}
	if l.MaxCollectionItems <= 0 {
		l.MaxCollectionItems = defaults.MaxCollectionItems
	}
	if l.MaxLoopNesting <= 0 {
		l.MaxLoopNesting = defaults.MaxLoopNesting
	}
	if l.MaxFilterCalls <= 0 {
		l.MaxFilterCalls = defaults.MaxFilterCalls
	}
	if l.RenderTimeout <= 0 {
		l.RenderTimeout = defaults.RenderTimeout
	}
	return l
}
