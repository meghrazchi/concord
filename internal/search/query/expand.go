package query

// Branch is one alternative of a query for engines whose free-text search
// cannot express OR or grouping (Meilisearch's q is a conjunction of
// words, phrases and negated words). A message matches the query when it
// matches any branch; it matches a branch when it contains every
// non-negated text term, none of the negated ones, and matches Filter.
type Branch struct {
	Text []TextTerm
	// Filter holds no Text node; nil matches everything.
	Filter Node
}

// TextTerm is a free-text term of a branch.
type TextTerm struct {
	Text
	Negated bool
}

// Expand rewrites a query into at most MaxBranches branches. Field
// predicates keep their structure (filters express AND, OR and NOT); only
// free text is distributed: (a OR b) from:x becomes "a" from:x, "b" from:x.
// Parse already refuses queries that expand past MaxBranches.
func Expand(q Query) ([]Branch, error) {
	if q.Root == nil {
		return []Branch{{}}, nil
	}
	return expandNode(nnf(q.Root, false))
}

// nnf pushes negations down to the leaves (De Morgan) for subtrees that
// hold free text; subtrees without text keep their negations, which every
// filter language expresses.
func nnf(n Node, negated bool) Node {
	if !hasText(n) {
		if negated {
			return negate(n)
		}
		return n
	}
	switch node := n.(type) {
	case Not:
		return nnf(node.Node, !negated)
	case And:
		out := make([]Node, len(node.Nodes))
		for i, c := range node.Nodes {
			out[i] = nnf(c, negated)
		}
		if negated {
			return newOr(out)
		}
		return newAnd(out)
	case Or:
		out := make([]Node, len(node.Nodes))
		for i, c := range node.Nodes {
			out[i] = nnf(c, negated)
		}
		if negated {
			return newAnd(out)
		}
		return newOr(out)
	}
	// A Text leaf.
	if negated {
		return Not{Node: n}
	}
	return n
}

func hasText(n Node) bool {
	switch node := n.(type) {
	case Text:
		return true
	case Not:
		return hasText(node.Node)
	case And:
		for _, c := range node.Nodes {
			if hasText(c) {
				return true
			}
		}
	case Or:
		for _, c := range node.Nodes {
			if hasText(c) {
				return true
			}
		}
	}
	return false
}

func tooComplex() error {
	return errorf(CodeTooComplex, 0,
		"free text inside OR expands to more than %d alternatives; use fewer OR groups around words", MaxBranches)
}

func expandNode(n Node) ([]Branch, error) {
	if !hasText(n) {
		return []Branch{{Filter: n}}, nil
	}
	switch node := n.(type) {
	case Text:
		return []Branch{{Text: []TextTerm{{Text: node}}}}, nil
	case Not:
		// nnf leaves Not only around a Text leaf here.
		if t, ok := node.Node.(Text); ok {
			return []Branch{{Text: []TextTerm{{Text: t, Negated: true}}}}, nil
		}
	case Or:
		return expandOr(node)
	case And:
		return expandAnd(node)
	}
	return nil, tooComplex()
}

func expandOr(x Or) ([]Branch, error) {
	var out []Branch
	for _, c := range x.Nodes {
		bs, err := expandNode(c)
		if err != nil {
			return nil, err
		}
		out = append(out, bs...)
		if len(out) > MaxBranches {
			return nil, tooComplex()
		}
	}
	return out, nil
}

func expandAnd(x And) ([]Branch, error) {
	out := []Branch{{}}
	for _, c := range x.Nodes {
		bs, err := expandNode(c)
		if err != nil {
			return nil, err
		}
		if len(out)*len(bs) > MaxBranches {
			return nil, tooComplex()
		}
		next := make([]Branch, 0, len(out)*len(bs))
		for _, a := range out {
			for _, b := range bs {
				next = append(next, join(a, b))
			}
		}
		out = next
	}
	return out, nil
}

func join(a, b Branch) Branch {
	text := make([]TextTerm, 0, len(a.Text)+len(b.Text))
	text = append(append(text, a.Text...), b.Text...)
	switch {
	case a.Filter == nil:
		return Branch{Text: text, Filter: b.Filter}
	case b.Filter == nil:
		return Branch{Text: text, Filter: a.Filter}
	}
	return Branch{Text: text, Filter: newAnd([]Node{a.Filter, b.Filter})}
}
