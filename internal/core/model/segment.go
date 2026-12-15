package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Limits of a segment filter.
const (
	// MaxSegmentFilterBytes bounds the JSON text of a filter.
	MaxSegmentFilterBytes = 8 * 1024
	// MaxSegmentDepth bounds the nesting of and, or and not.
	MaxSegmentDepth = 5
	// MaxSegmentConditions bounds the leaf conditions of one filter.
	MaxSegmentConditions = 50
	// MaxSegmentInValues bounds the list of an "in" condition.
	MaxSegmentInValues = 100
	// MaxSegmentStringBytes bounds a string operand.
	MaxSegmentStringBytes = 256
	// attributesPrefix starts the field name of a contact attribute.
	attributesPrefix = "attributes."
)

// SegmentOp is a comparison of a segment condition.
type SegmentOp string

// Segment operators.
const (
	OpEq         SegmentOp = "eq"
	OpNeq        SegmentOp = "neq"
	OpIn         SegmentOp = "in"
	OpContains   SegmentOp = "contains"
	OpStartsWith SegmentOp = "starts_with"
	OpGt         SegmentOp = "gt"
	OpGte        SegmentOp = "gte"
	OpLt         SegmentOp = "lt"
	OpLte        SegmentOp = "lte"
	OpExists     SegmentOp = "exists"
	OpMissing    SegmentOp = "missing"
)

// SegmentField is a contact field a condition may test.
type SegmentField string

// Fixed segment fields; attributes are "attributes.<name>".
const (
	FieldEmail         SegmentField = "email"
	FieldStatus        SegmentField = "status"
	FieldTimezone      SegmentField = "timezone"
	FieldConsentSource SegmentField = "consent_source"
	FieldConsentAt     SegmentField = "consent_at"
	FieldCreatedAt     SegmentField = "created_at"
)

// fieldKind is the type of value a field holds.
type fieldKind int

const (
	kindText fieldKind = iota
	kindTime
	kindAttribute
)

// fixedFields maps each fixed field to its value kind and allowed operators.
var fixedFields = map[SegmentField]struct {
	kind fieldKind
	ops  []SegmentOp
}{
	FieldEmail:         {kindText, []SegmentOp{OpEq, OpNeq, OpIn, OpContains, OpStartsWith}},
	FieldStatus:        {kindText, []SegmentOp{OpEq, OpNeq, OpIn}},
	FieldTimezone:      {kindText, []SegmentOp{OpEq, OpNeq, OpIn, OpExists, OpMissing}},
	FieldConsentSource: {kindText, []SegmentOp{OpEq, OpNeq, OpIn, OpStartsWith}},
	FieldConsentAt:     {kindTime, []SegmentOp{OpGt, OpGte, OpLt, OpLte}},
	FieldCreatedAt:     {kindTime, []SegmentOp{OpGt, OpGte, OpLt, OpLte}},
}

var attributeOps = []SegmentOp{OpEq, OpNeq, OpIn, OpContains, OpStartsWith, OpGt, OpGte, OpLt, OpLte, OpExists, OpMissing}

// SegmentCondition compares one contact field with a value.
type SegmentCondition struct {
	// Field is a fixed field or "attributes.<name>".
	Field string
	// Op is the comparison.
	Op SegmentOp
	// Value is the operand: a string, a float64, a bool or, for a time
	// field, a time.Time. Nil for exists and missing.
	Value any
	// Values is the operand list of "in": all strings or all numbers.
	Values []any
}

// Text returns the operand when it is text, and "" otherwise.
func (c SegmentCondition) Text() string {
	text, isText := c.Value.(string)
	if !isText {
		return ""
	}
	return text
}

// Time returns the operand when it is a time, and the zero time otherwise.
func (c SegmentCondition) Time() time.Time {
	at, isTime := c.Value.(time.Time)
	if !isTime {
		return time.Time{}
	}
	return at
}

// Number returns the operand when it is a number, and 0 otherwise.
func (c SegmentCondition) Number() float64 {
	number, isNumber := c.Value.(float64)
	if !isNumber {
		return 0
	}
	return number
}

// TextList returns the string members of the operand list of "in".
func (c SegmentCondition) TextList() []string {
	list := make([]string, 0, len(c.Values))
	for _, value := range c.Values {
		if text, isText := value.(string); isText {
			list = append(list, text)
		}
	}
	return list
}

// NumberList returns the numeric members of the operand list of "in".
func (c SegmentCondition) NumberList() []float64 {
	list := make([]float64, 0, len(c.Values))
	for _, value := range c.Values {
		if number, isNumber := value.(float64); isNumber {
			list = append(list, number)
		}
	}
	return list
}

// AttributeName returns the attribute a condition tests and true, or false
// for a fixed field.
func (c SegmentCondition) AttributeName() (string, bool) {
	return strings.CutPrefix(c.Field, attributesPrefix)
}

// SegmentFilter is a boolean expression over contact fields: exactly one of
// And, Or, Not and Condition is set. A segment filter is data: the store
// evaluates it with parameters only, never as text.
type SegmentFilter struct {
	And       []SegmentFilter
	Or        []SegmentFilter
	Not       *SegmentFilter
	Condition *SegmentCondition
}

// Validate checks the structure and the limits of a filter that was built in
// code (ParseSegmentFilter validates what it reads).
func (f SegmentFilter) Validate() error {
	conditions := 0
	return validateNode(&f, 1, &conditions)
}

var errSegment = errors.New("segment")

func segmentInvalid(why string) error { return Invalid("filter", why) }

func validateNode(node *SegmentFilter, depth int, conditions *int) error {
	if depth > MaxSegmentDepth {
		return segmentInvalid(fmt.Sprintf("nests more than %d levels", MaxSegmentDepth))
	}
	set := 0
	if node.And != nil {
		set++
	}
	if node.Or != nil {
		set++
	}
	if node.Not != nil {
		set++
	}
	if node.Condition != nil {
		set++
	}
	if set != 1 {
		return segmentInvalid("every node is exactly one of and, or, not or a condition")
	}
	switch {
	case node.And != nil:
		return validateChildren("and", node.And, depth, conditions)
	case node.Or != nil:
		return validateChildren("or", node.Or, depth, conditions)
	case node.Not != nil:
		return validateNode(node.Not, depth+1, conditions)
	default:
		*conditions++
		if *conditions > MaxSegmentConditions {
			return segmentInvalid(fmt.Sprintf("more than %d conditions", MaxSegmentConditions))
		}
		return validateCondition(node.Condition)
	}
}

func validateChildren(name string, children []SegmentFilter, depth int, conditions *int) error {
	if len(children) == 0 || len(children) > MaxSegmentConditions {
		return segmentInvalid(name + " needs 1-" + strconv.Itoa(MaxSegmentConditions) + " children")
	}
	for i := range children {
		if err := validateNode(&children[i], depth+1, conditions); err != nil {
			return err
		}
	}
	return nil
}

func validateCondition(condition *SegmentCondition) error {
	kind, allowed, err := fieldRules(condition.Field)
	if err != nil {
		return err
	}
	if !slices.Contains(allowed, condition.Op) {
		return segmentInvalid("operator " + string(condition.Op) + " does not apply to " + truncate(condition.Field))
	}
	switch condition.Op {
	case OpExists, OpMissing:
		if condition.Value != nil || condition.Values != nil {
			return segmentInvalid("exists and missing take no value")
		}
		return nil
	case OpIn:
		return validateInValues(condition, kind)
	default:
		if condition.Values != nil {
			return segmentInvalid("only in takes a list")
		}
		return validateOperand(condition, kind, condition.Value)
	}
}

func truncate(s string) string {
	if len(s) > 80 {
		return s[:80]
	}
	return s
}

// fieldRules returns the value kind and operators of a field name.
func fieldRules(field string) (fieldKind, []SegmentOp, error) {
	if name, ok := strings.CutPrefix(field, attributesPrefix); ok {
		if !attributeKeyRE.MatchString(name) {
			return 0, nil, segmentInvalid("attribute names are letters, digits and '_', up to 64 characters")
		}
		return kindAttribute, attributeOps, nil
	}
	rules, ok := fixedFields[SegmentField(field)]
	if !ok {
		return 0, nil, segmentInvalid("unknown field " + truncate(field))
	}
	return rules.kind, rules.ops, nil
}

func validateInValues(condition *SegmentCondition, kind fieldKind) error {
	if condition.Value != nil || len(condition.Values) == 0 || len(condition.Values) > MaxSegmentInValues {
		return segmentInvalid(fmt.Sprintf("in takes a list of 1-%d values", MaxSegmentInValues))
	}
	_, firstIsNumber := condition.Values[0].(float64)
	for _, value := range condition.Values {
		_, isNumber := value.(float64)
		if isNumber != firstIsNumber {
			return segmentInvalid("a list holds only strings or only numbers")
		}
		if err := validateOperand(condition, kind, value); err != nil {
			return err
		}
	}
	return nil
}

func validateOperand(condition *SegmentCondition, kind fieldKind, value any) error {
	switch kind {
	case kindTime:
		if _, ok := value.(time.Time); !ok {
			return segmentInvalid("a time field compares with an RFC 3339 time")
		}
		return nil
	case kindAttribute:
		return validateAttributeOperand(condition.Op, value)
	default:
		text, ok := value.(string)
		if !ok {
			return segmentInvalid("a text field compares with text")
		}
		if err := checkText(text); err != nil {
			return err
		}
		if condition.Field == string(FieldStatus) && !ContactStatus(text).Valid() {
			return segmentInvalid("status is pending, subscribed, unsubscribed, bounced or complained")
		}
		return nil
	}
}

func validateAttributeOperand(operator SegmentOp, value any) error {
	switch typed := value.(type) {
	case string:
		if operator == OpGt || operator == OpGte || operator == OpLt || operator == OpLte {
			return segmentInvalid("greater and less comparisons need a number")
		}
		return checkText(typed)
	case float64:
		if operator == OpContains || operator == OpStartsWith {
			return segmentInvalid("contains and starts_with need text")
		}
		return nil
	case bool:
		if operator != OpEq && operator != OpNeq {
			return segmentInvalid("a boolean compares with eq or neq")
		}
		return nil
	default:
		return segmentInvalid("an attribute compares with text, a number or a boolean")
	}
}

func checkText(text string) error {
	if len(text) > MaxSegmentStringBytes || strings.ContainsRune(text, 0) {
		return segmentInvalid(fmt.Sprintf("text operands are at most %d bytes without NUL", MaxSegmentStringBytes))
	}
	return nil
}

// rawSegment is the wire form of a node.
type rawSegment struct {
	And   []rawSegment    `json:"and,omitempty"`
	Or    []rawSegment    `json:"or,omitempty"`
	Not   *rawSegment     `json:"not,omitempty"`
	Field string          `json:"field,omitempty"`
	Op    string          `json:"op,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
}

// ParseSegmentFilter reads and validates a filter from its JSON form:
//
//	{"and":[{"field":"status","op":"eq","value":"subscribed"},
//	        {"not":{"field":"attributes.plan","op":"eq","value":"free"}}]}
//
// A node is {"and":[...]}, {"or":[...]}, {"not":{...}} or a condition
// {"field","op","value"}. Unknown members, trailing data, more than
// MaxSegmentFilterBytes and anything Validate refuses are ErrInvalid.
func ParseSegmentFilter(data []byte) (*SegmentFilter, error) {
	if len(data) == 0 || len(data) > MaxSegmentFilterBytes {
		return nil, segmentInvalid(fmt.Sprintf("must be 1-%d bytes of JSON", MaxSegmentFilterBytes))
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	var raw rawSegment
	if err := decoder.Decode(&raw); err != nil {
		return nil, segmentInvalid("is not a valid filter document")
	}
	if decoder.More() {
		return nil, segmentInvalid("has data after the filter")
	}
	if _, err := decoder.Token(); err == nil {
		return nil, segmentInvalid("has data after the filter")
	}
	filter, err := fromRaw(&raw, 1)
	if err != nil {
		return nil, err
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}
	return filter, nil
}

func fromRaw(raw *rawSegment, depth int) (*SegmentFilter, error) {
	if depth > MaxSegmentDepth {
		return nil, segmentInvalid(fmt.Sprintf("nests more than %d levels", MaxSegmentDepth))
	}
	isCondition := raw.Field != "" || raw.Op != "" || len(raw.Value) > 0
	set := 0
	for _, present := range []bool{raw.And != nil, raw.Or != nil, raw.Not != nil, isCondition} {
		if present {
			set++
		}
	}
	if set != 1 {
		return nil, segmentInvalid("every node is exactly one of and, or, not or a condition")
	}
	switch {
	case raw.And != nil:
		children, err := childrenFromRaw(raw.And, depth)
		return &SegmentFilter{And: children}, err
	case raw.Or != nil:
		children, err := childrenFromRaw(raw.Or, depth)
		return &SegmentFilter{Or: children}, err
	case raw.Not != nil:
		inner, err := fromRaw(raw.Not, depth+1)
		if err != nil {
			return nil, err
		}
		return &SegmentFilter{Not: inner}, nil
	default:
		condition, err := conditionFromRaw(raw)
		return &SegmentFilter{Condition: condition}, err
	}
}

func childrenFromRaw(raws []rawSegment, depth int) ([]SegmentFilter, error) {
	if len(raws) > MaxSegmentConditions {
		return nil, segmentInvalid(fmt.Sprintf("more than %d children", MaxSegmentConditions))
	}
	out := make([]SegmentFilter, 0, len(raws))
	for i := range raws {
		child, err := fromRaw(&raws[i], depth+1)
		if err != nil {
			return nil, err
		}
		out = append(out, *child)
	}
	return out, nil
}

func conditionFromRaw(raw *rawSegment) (*SegmentCondition, error) {
	condition := &SegmentCondition{Field: raw.Field, Op: SegmentOp(raw.Op)}
	kind, _, err := fieldRules(raw.Field)
	if err != nil {
		return nil, err
	}
	if len(raw.Value) == 0 || string(raw.Value) == "null" {
		return condition, nil
	}
	if condition.Op == OpIn {
		var list []json.RawMessage
		if err := json.Unmarshal(raw.Value, &list); err != nil {
			return nil, segmentInvalid("in takes a list")
		}
		if len(list) > MaxSegmentInValues {
			return nil, segmentInvalid(fmt.Sprintf("in takes at most %d values", MaxSegmentInValues))
		}
		for _, item := range list {
			value, err := operandFromRaw(item, kind)
			if err != nil {
				return nil, err
			}
			condition.Values = append(condition.Values, value)
		}
		if condition.Values == nil {
			condition.Values = []any{}
		}
		return condition, nil
	}
	condition.Value, err = operandFromRaw(raw.Value, kind)
	return condition, err
}

func operandFromRaw(raw json.RawMessage, kind fieldKind) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, segmentInvalid("a value is not JSON")
	}
	switch typed := value.(type) {
	case string:
		if kind == kindTime {
			at, err := time.Parse(time.RFC3339, typed)
			if err != nil {
				return nil, segmentInvalid("a time is RFC 3339, such as 2026-01-31T00:00:00Z")
			}
			return at.UTC(), nil
		}
		return typed, nil
	case json.Number:
		number, err := typed.Float64()
		if err != nil {
			return nil, segmentInvalid("a number is out of range")
		}
		return number, nil
	case bool:
		return typed, nil
	default:
		return nil, segmentInvalid("a value is text, a number or a boolean")
	}
}

// MarshalJSON writes the wire form ParseSegmentFilter reads.
func (f SegmentFilter) MarshalJSON() ([]byte, error) {
	raw, err := toRaw(&f)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("segment: %w", err)
	}
	return encoded, nil
}

func toRaw(node *SegmentFilter) (rawSegment, error) {
	switch {
	case node.And != nil:
		children, err := childrenToRaw(node.And)
		return rawSegment{And: children}, err
	case node.Or != nil:
		children, err := childrenToRaw(node.Or)
		return rawSegment{Or: children}, err
	case node.Not != nil:
		inner, err := toRaw(node.Not)
		return rawSegment{Not: &inner}, err
	case node.Condition != nil:
		return conditionToRaw(node.Condition)
	default:
		return rawSegment{}, errSegment
	}
}

func childrenToRaw(children []SegmentFilter) ([]rawSegment, error) {
	out := make([]rawSegment, len(children))
	for i := range children {
		var err error
		if out[i], err = toRaw(&children[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func conditionToRaw(condition *SegmentCondition) (rawSegment, error) {
	raw := rawSegment{Field: condition.Field, Op: string(condition.Op)}
	var value any
	switch {
	case condition.Values != nil:
		list := make([]any, len(condition.Values))
		for i, item := range condition.Values {
			list[i] = operandToJSON(item)
		}
		value = list
	case condition.Value != nil:
		value = operandToJSON(condition.Value)
	default:
		return raw, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return rawSegment{}, fmt.Errorf("segment: %w", err)
	}
	raw.Value = encoded
	return raw, nil
}

func operandToJSON(value any) any {
	if at, ok := value.(time.Time); ok {
		return at.UTC().Format(time.RFC3339Nano)
	}
	return value
}

// Match reports whether the contact satisfies the filter. It is the
// reference semantics of a segment: the PostgreSQL driver's SQL must select
// exactly the contacts Match accepts. A missing attribute never satisfies a
// condition except neq and missing; comparing different types (a number with
// text) never matches.
func (f SegmentFilter) Match(contact *Contact) bool {
	switch {
	case f.And != nil:
		for i := range f.And {
			if !f.And[i].Match(contact) {
				return false
			}
		}
		return true
	case f.Or != nil:
		for i := range f.Or {
			if f.Or[i].Match(contact) {
				return true
			}
		}
		return false
	case f.Not != nil:
		return !f.Not.Match(contact)
	case f.Condition != nil:
		return f.Condition.matches(contact)
	default:
		return false
	}
}

func (c *SegmentCondition) matches(contact *Contact) bool {
	if name, isAttribute := c.AttributeName(); isAttribute {
		return c.matchesAttribute(contact.Attributes, name)
	}
	switch SegmentField(c.Field) {
	case FieldEmail:
		return c.matchesText(strings.ToLower(contact.Email), true)
	case FieldStatus:
		return c.matchesText(string(contact.Status), false)
	case FieldTimezone:
		return c.matchesOptionalText(contact.Timezone)
	case FieldConsentSource:
		return c.matchesText(contact.Consent.Source, false)
	case FieldConsentAt:
		return c.matchesTime(contact.Consent.At)
	case FieldCreatedAt:
		return c.matchesTime(contact.CreatedAt)
	default:
		return false
	}
}

// matchesOptionalText tests a field that may be empty (timezone): an empty
// value compares as the empty text, and exists and missing test for it.
func (c *SegmentCondition) matchesOptionalText(text string) bool {
	switch c.Op {
	case OpExists:
		return text != ""
	case OpMissing:
		return text == ""
	default:
		return c.matchesText(text, false)
	}
}

// matchesText applies a text operator; fold compares case-insensitively
// (email, a citext column).
func (c *SegmentCondition) matchesText(text string, fold bool) bool {
	norm := func(s string) string {
		if fold {
			return strings.ToLower(s)
		}
		return s
	}
	operand := c.Text()
	switch c.Op {
	case OpEq:
		return text == norm(operand)
	case OpNeq:
		return text != norm(operand)
	case OpIn:
		for _, item := range c.Values {
			if s, ok := item.(string); ok && text == norm(s) {
				return true
			}
		}
		return false
	case OpContains:
		return strings.Contains(text, norm(operand))
	case OpStartsWith:
		return strings.HasPrefix(text, norm(operand))
	default:
		return false
	}
}

func (c *SegmentCondition) matchesTime(at time.Time) bool {
	operand := c.Time()
	switch c.Op {
	case OpGt:
		return at.After(operand)
	case OpGte:
		return !at.Before(operand)
	case OpLt:
		return at.Before(operand)
	case OpLte:
		return !at.After(operand)
	default:
		return false
	}
}

func (c *SegmentCondition) matchesAttribute(attributes map[string]any, name string) bool {
	value, present := attributes[name]
	present = present && value != nil
	switch c.Op {
	case OpExists:
		return present
	case OpMissing:
		return !present
	case OpNeq:
		return !c.attributeEquals(value, present)
	case OpEq:
		return c.attributeEquals(value, present)
	case OpIn:
		if !present {
			return false
		}
		for _, item := range c.Values {
			if sameScalar(value, item) {
				return true
			}
		}
		return false
	case OpContains, OpStartsWith:
		text, isText := value.(string)
		operand := c.Text()
		if !present || !isText {
			return false
		}
		if c.Op == OpContains {
			return strings.Contains(text, operand)
		}
		return strings.HasPrefix(text, operand)
	default:
		return compareNumber(c.Op, value, c.Value)
	}
}

func (c *SegmentCondition) attributeEquals(value any, present bool) bool {
	return present && sameScalar(value, c.Value)
}

// sameScalar compares an attribute with an operand of the same JSON type.
func sameScalar(attribute, operand any) bool {
	switch typed := operand.(type) {
	case string:
		text, ok := attribute.(string)
		return ok && text == typed
	case float64:
		number, ok := asNumber(attribute)
		return ok && number == typed
	case bool:
		flag, ok := attribute.(bool)
		return ok && flag == typed
	default:
		return false
	}
}

func asNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		number, err := typed.Float64()
		return number, err == nil
	default:
		return 0, false
	}
}

func compareNumber(op SegmentOp, attribute, operand any) bool {
	left, ok := asNumber(attribute)
	right, isNumber := operand.(float64)
	if !ok || !isNumber {
		return false
	}
	switch op {
	case OpGt:
		return left > right
	case OpGte:
		return left >= right
	case OpLt:
		return left < right
	case OpLte:
		return left <= right
	default:
		return false
	}
}
