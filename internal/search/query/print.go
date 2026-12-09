package query

import (
	"strings"
	"time"
)

// render prints n; grouped is true where an Or must be parenthesised
// (inside And or Not).
func render(n Node, grouped bool) string {
	switch node := n.(type) {
	case And:
		parts := make([]string, len(node.Nodes))
		for i, c := range node.Nodes {
			parts[i] = render(c, true)
		}
		s := strings.Join(parts, " ")
		if grouped {
			// An And inside Not needs parentheses; inside an And it was
			// flattened, inside an Or it binds tighter (grouped is false).
			return "(" + s + ")"
		}
		return s
	case Or:
		parts := make([]string, len(node.Nodes))
		for i, c := range node.Nodes {
			parts[i] = render(c, false)
		}
		s := strings.Join(parts, " OR ")
		if grouped {
			return "(" + s + ")"
		}
		return s
	case Not:
		return "-" + render(node.Node, true)
	default:
		return renderLeaf(n)
	}
}

func renderLeaf(n Node) string {
	switch node := n.(type) {
	case Text:
		if node.Phrase {
			return quote(node.Value)
		}
		return node.Value
	case Party:
		return node.Role.String() + ":" + fieldValue(node.Value)
	case Subject:
		return "subject:" + fieldValue(node.Value)
	case Attachment:
		if node.Type == "" {
			return "has:attachment"
		}
		return "type:" + node.Type
	case Folder:
		return "in:" + node.Name
	case Tag:
		return "tag:" + node.Name
	case Flag:
		return renderFlag(node)
	case Date:
		return pick(node.Before, "before:", "after:") + node.Day.Format(time.DateOnly)
	case Size:
		return pick(node.Larger, "larger:", "smaller:") + formatSize(node.Bytes)
	default:
		return ""
	}
}

func renderFlag(f Flag) string {
	switch {
	case f.Kind == Starred:
		return "is:starred"
	case f.Value:
		return "is:unread"
	default:
		return "is:read"
	}
}

func pick(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}

// fieldValue prints the value of a field term: bare when it reads back as
// itself, quoted otherwise.
func fieldValue(v string) string {
	for i := range len(v) {
		if isBreak(v[i]) {
			return quote(v)
		}
	}
	return v
}

// bareWord reports whether a free-text word reads back as itself unquoted.
func bareWord(w string) bool {
	if w == "" || w[0] == '-' || w == "AND" || w == "OR" || w == "NOT" {
		return false
	}
	for i := range len(w) {
		if isBreak(w[i]) {
			return false
		}
	}
	_, _, field := splitField(w)
	return !field
}

func quote(v string) string {
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte('"')
	for i := range len(v) {
		if v[i] == '"' || v[i] == '\\' {
			b.WriteByte('\\')
		}
		b.WriteByte(v[i])
	}
	b.WriteByte('"')
	return b.String()
}
