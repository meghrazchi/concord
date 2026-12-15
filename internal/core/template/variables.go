package template

import (
	"encoding/json"
	"fmt"
	"regexp"
)

var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// ValidateVariables checks the variables of a render against limits: names
// are identifiers, values are JSON values (null, boolean, number, string,
// array, object), nesting and arrays are bounded, and the JSON encoding is
// at most MaxVariablesBytes. Limits' zero fields take their defaults.
func ValidateVariables(variables map[string]any, limits Limits) error {
	limits = limits.withDefaults()
	if err := validateValue(variables, 0, limits); err != nil {
		return err
	}
	encoded, err := json.Marshal(variables)
	if err != nil {
		return fail(ErrVariables, "the variables must be JSON values")
	}
	if len(encoded) > limits.MaxVariablesBytes {
		return fail(ErrLimit, fmt.Sprintf("the variables may be at most %d bytes as JSON", limits.MaxVariablesBytes))
	}
	return nil
}

func validateValue(value any, depth int, limits Limits) error {
	if depth > limits.MaxVariableDepth {
		return fail(ErrLimit, fmt.Sprintf("variables may nest at most %d levels", limits.MaxVariableDepth))
	}
	switch typed := value.(type) {
	case nil, bool, string, float64, float32, int, int32, int64, uint32, uint64:
		return nil
	case []any:
		if len(typed) > limits.MaxCollectionItems {
			return fail(ErrLimit, fmt.Sprintf("a list variable may have at most %d items", limits.MaxCollectionItems))
		}
		for _, item := range typed {
			if err := validateValue(item, depth+1, limits); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if len(typed) > limits.MaxCollectionItems {
			return fail(ErrLimit, fmt.Sprintf("an object variable may have at most %d keys", limits.MaxCollectionItems))
		}
		for key, item := range typed {
			if !variableName.MatchString(key) {
				return fail(ErrVariables, "variable names must be 1-64 characters of letters, digits and '_', not starting with a digit")
			}
			if err := validateValue(item, depth+1, limits); err != nil {
				return err
			}
		}
		return nil
	default:
		return fail(ErrVariables, "the variables must be JSON values")
	}
}
