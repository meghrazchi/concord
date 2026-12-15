package postgres

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
)

// contactSelect is the column list of a contact row, in the order scanContact
// reads them.
const contactSelect = `c.id, c.org_id, c.email, c.attributes, c.timezone, c.status, c.consent_source, c.consent_at,
	COALESCE(host(c.consent_ip), '')::text, c.double_opt_in_at, c.created_at, c.updated_at`

// sqlBuilder collects the text and the arguments of one statement. Every
// value of a request reaches the statement as a parameter, so a filter can
// never change its shape: the text is made of fixed fragments and
// placeholders only, and field names come from a closed list.
type sqlBuilder struct {
	text strings.Builder
	args []any
}

// param adds a value and returns its placeholder.
func (b *sqlBuilder) param(value any) string {
	b.args = append(b.args, value)
	return "$" + strconv.Itoa(len(b.args))
}

func (b *sqlBuilder) write(format string, args ...any) {
	fmt.Fprintf(&b.text, format, args...)
}

// likeEscape escapes the LIKE wildcards of a literal operand.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// contactWhere writes the WHERE clause of a contact query for filter,
// starting with the tenant. It returns the audience's existence check the
// caller makes when a static audience is named.
func (b *sqlBuilder) contactWhere(org any, filter model.ContactFilter) error {
	b.write("c.org_id = %s", b.param(org))
	if filter.Status != "" {
		b.write(" AND c.status = %s::text", b.param(string(filter.Status)))
	}
	if filter.AudienceID != "" {
		audience, err := fromModel(filter.AudienceID.UUID())
		if err != nil {
			return notFound("audience")
		}
		b.write(" AND EXISTS (SELECT 1 FROM audience_members m WHERE m.org_id = c.org_id AND m.audience_id = %s::uuid AND m.contact_id = c.id)",
			b.param(audience))
	}
	if filter.Segment != nil {
		b.write(" AND ")
		return b.segment(filter.Segment)
	}
	return nil
}

// segment writes the boolean expression of a validated segment filter.
func (b *sqlBuilder) segment(filter *model.SegmentFilter) error {
	switch {
	case filter.And != nil:
		return b.group(" AND ", filter.And)
	case filter.Or != nil:
		return b.group(" OR ", filter.Or)
	case filter.Not != nil:
		b.write("(NOT ")
		if err := b.segment(filter.Not); err != nil {
			return err
		}
		b.write(")")
		return nil
	case filter.Condition != nil:
		return b.condition(filter.Condition)
	default:
		return model.Invalid("filter", "an empty node")
	}
}

func (b *sqlBuilder) group(joiner string, children []model.SegmentFilter) error {
	b.write("(")
	for i := range children {
		if i > 0 {
			b.write("%s", joiner)
		}
		if err := b.segment(&children[i]); err != nil {
			return err
		}
	}
	b.write(")")
	return nil
}

// condition writes one leaf. Every leaf is a plain boolean (never NULL), so
// NOT and OR compose without three-valued surprises.
func (b *sqlBuilder) condition(condition *model.SegmentCondition) error {
	if name, ok := condition.AttributeName(); ok {
		return b.attributeCondition(condition, name)
	}
	switch model.SegmentField(condition.Field) {
	case model.FieldEmail:
		return b.emailCondition(condition)
	case model.FieldStatus:
		return b.textCondition(condition, "condition.status")
	case model.FieldTimezone:
		return b.textCondition(condition, "COALESCE(condition.timezone, '')")
	case model.FieldConsentSource:
		return b.textCondition(condition, "condition.consent_source")
	case model.FieldConsentAt:
		return b.timeCondition(condition, "condition.consent_at")
	case model.FieldCreatedAt:
		return b.timeCondition(condition, "condition.created_at")
	default:
		return model.Invalid("filter", "unknown field")
	}
}

func textOperands(condition *model.SegmentCondition, fold bool) ([]string, string) {
	norm := func(text string) string {
		if fold {
			return strings.ToLower(text)
		}
		return text
	}
	list := condition.TextList()
	for i := range list {
		list[i] = norm(list[i])
	}
	return list, norm(condition.Text())
}

func (b *sqlBuilder) emailCondition(c *model.SegmentCondition) error {
	list, operand := textOperands(c, true)
	switch c.Op {
	case model.OpEq:
		b.write("(c.email = %s::citext)", b.param(operand))
	case model.OpNeq:
		b.write("(c.email <> %s::citext)", b.param(operand))
	case model.OpIn:
		b.write("(c.email = ANY(%s::citext[]))", b.param(list))
	case model.OpContains:
		b.write(`(lower(c.email::text) LIKE %s::text ESCAPE '\')`, b.param("%"+likeEscape(operand)+"%"))
	case model.OpStartsWith:
		b.write(`(lower(c.email::text) LIKE %s::text ESCAPE '\')`, b.param(likeEscape(operand)+"%"))
	default:
		return model.Invalid("filter", "operator does not apply to email")
	}
	return nil
}

func (b *sqlBuilder) textCondition(c *model.SegmentCondition, column string) error {
	list, operand := textOperands(c, false)
	switch c.Op {
	case model.OpEq:
		b.write("(%s = %s::text)", column, b.param(operand))
	case model.OpNeq:
		b.write("(%s <> %s::text)", column, b.param(operand))
	case model.OpIn:
		b.write("(%s = ANY(%s::text[]))", column, b.param(list))
	case model.OpStartsWith:
		b.write(`(%s LIKE %s::text ESCAPE '\')`, column, b.param(likeEscape(operand)+"%"))
	case model.OpExists:
		b.write("(%s <> '')", column)
	case model.OpMissing:
		b.write("(%s = '')", column)
	default:
		return model.Invalid("filter", "operator does not apply to this field")
	}
	return nil
}

var comparisons = map[model.SegmentOp]string{model.OpGt: ">", model.OpGte: ">=", model.OpLt: "<", model.OpLte: "<="}

func (b *sqlBuilder) timeCondition(c *model.SegmentCondition, column string) error {
	operator, ok := comparisons[c.Op]
	if !ok || c.Time().IsZero() {
		return model.Invalid("filter", "operator does not apply to a time")
	}
	b.write("(%s %s %s::timestamptz)", column, operator, b.param(c.Time()))
	return nil
}

// attributeCondition writes a condition on one attribute. The attribute name
// is a parameter too. Type checks use CASE, which PostgreSQL evaluates in
// order, so a cast never sees a value of the wrong type.
func (b *sqlBuilder) attributeCondition(condition *model.SegmentCondition, name string) error {
	value := "(condition.attributes -> " + b.param(name) + "::text)"
	text := "(condition.attributes ->> $" + strconv.Itoa(len(b.args)) + "::text)"
	switch condition.Op {
	case model.OpExists:
		b.write("COALESCE(jsonb_typeof(%s) <> 'null', false)", value)
	case model.OpMissing:
		b.write("(NOT COALESCE(jsonb_typeof(%s) <> 'null', false))", value)
	case model.OpEq:
		return b.attributeEquals(value, text, condition.Value)
	case model.OpNeq:
		b.write("(NOT ")
		if err := b.attributeEquals(value, text, condition.Value); err != nil {
			return err
		}
		b.write(")")
	case model.OpIn:
		return b.attributeIn(value, text, condition)
	case model.OpContains:
		b.write(`COALESCE(CASE WHEN jsonb_typeof(%s) = 'string' THEN %s LIKE %s::text ESCAPE '\' END, false)`,
			value, text, b.param("%"+likeEscape(condition.Text())+"%"))
	case model.OpStartsWith:
		b.write(`COALESCE(CASE WHEN jsonb_typeof(%s) = 'string' THEN %s LIKE %s::text ESCAPE '\' END, false)`,
			value, text, b.param(likeEscape(condition.Text())+"%"))
	default:
		operator, ok := comparisons[condition.Op]
		if _, isNumber := condition.Value.(float64); !ok || !isNumber {
			return model.Invalid("filter", "operator does not apply to an attribute")
		}
		b.write("COALESCE(CASE WHEN jsonb_typeof(%s) = 'number' THEN %s::numeric %s %s::text::numeric END, false)",
			value, text, operator, b.param(strconv.FormatFloat(condition.Number(), 'g', -1, 64)))
	}
	return nil
}

func (b *sqlBuilder) attributeEquals(value, text string, operand any) error {
	switch typed := operand.(type) {
	case string:
		b.write("COALESCE(CASE WHEN jsonb_typeof(%s) = 'string' THEN %s = %s::text END, false)", value, text, b.param(typed))
	case float64:
		b.write("COALESCE(CASE WHEN jsonb_typeof(%s) = 'number' THEN %s::numeric = %s::text::numeric END, false)",
			value, text, b.param(strconv.FormatFloat(typed, 'g', -1, 64)))
	case bool:
		b.write("COALESCE(%s = to_jsonb(%s::boolean), false)", value, b.param(typed))
	default:
		return model.Invalid("filter", "an attribute compares with text, a number or a boolean")
	}
	return nil
}

func (b *sqlBuilder) attributeIn(value, text string, condition *model.SegmentCondition) error {
	if len(condition.Values) == 0 {
		return model.Invalid("filter", "in takes a list")
	}
	if _, numeric := condition.Values[0].(float64); numeric {
		numbers := condition.NumberList()
		list := make([]string, 0, len(numbers))
		for _, number := range numbers {
			list = append(list, strconv.FormatFloat(number, 'g', -1, 64))
		}
		b.write("COALESCE(CASE WHEN jsonb_typeof(%s) = 'number' THEN %s::numeric = ANY(%s::text[]::numeric[]) END, false)",
			value, text, b.param(list))
		return nil
	}
	b.write("COALESCE(CASE WHEN jsonb_typeof(%s) = 'string' THEN %s = ANY(%s::text[]) END, false)",
		value, text, b.param(condition.TextList()))
	return nil
}
