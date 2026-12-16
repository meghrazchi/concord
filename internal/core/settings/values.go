package settings

import (
	"errors"
	"fmt"
	"math"
	"slices"
)

// ErrOutsideBounds reports an integer value outside the bounds its reader
// accepts. Catalog ranges keep values far inside them, so it means a broken
// catalog or a layer written around the catalog's validation.
var ErrOutsideBounds = errors.New("value is outside the accepted bounds")

// Int64 returns an integer setting's effective value. Errors: ErrType when
// the setting is not an integer.
func (e Effective) Int64() (int64, error) {
	value, ok := e.Value.(int64)
	if !ok {
		return 0, fmt.Errorf("settings: %w: %T is not an integer", ErrType, e.Value)
	}
	return value, nil
}

// Int returns an integer setting's effective value as an int, refused with
// ErrOutsideBounds when it is below minimum or above maximum, or outside the
// 32-bit range whatever the bounds. Readers use it instead of converting the
// 64-bit value themselves, so no caller can truncate or wrap a limit.
// Errors: ErrType, ErrOutsideBounds.
func (e Effective) Int(minimum, maximum int) (int, error) {
	value, err := e.Int64()
	if err != nil {
		return 0, err
	}
	if value < math.MinInt32 || value > math.MaxInt32 || value < int64(minimum) || value > int64(maximum) {
		return 0, fmt.Errorf("settings: %w: %d not in [%d, %d]", ErrOutsideBounds, value, minimum, maximum)
	}
	return int(value), nil
}

// StringList returns a list setting's effective value. The caller owns the
// returned slice. Errors: ErrType when the setting is not a list.
func (e Effective) StringList() ([]string, error) {
	value, ok := e.Value.([]string)
	if !ok {
		return nil, fmt.Errorf("settings: %w: %T is not a list", ErrType, e.Value)
	}
	return slices.Clone(value), nil
}
