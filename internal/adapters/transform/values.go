package transform

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// numeric converts Go numeric kinds (and json.Number) to float64.
func numeric(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int8:
		return float64(x), true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint8:
		return float64(x), true
	case uint16:
		return float64(x), true
	case uint32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float32:
		return float64(x), true
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

var timeLayouts = []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02"}

func parseTime(s string, layout string) (time.Time, error) {
	if layout != "" {
		return time.Parse(layout, s)
	}
	for _, l := range timeLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognised time %q", s)
}

// compare orders two values when they are comparable: both numeric, both
// strings, both bools (eq only) or time vs time/RFC3339 string.
func compare(a, b any) (int, bool) {
	if fa, ok := numeric(a); ok {
		if fb, ok := numeric(b); ok {
			return cmpOrdered(fa, fb), true
		}
		return 0, false
	}
	switch x := a.(type) {
	case string:
		switch y := b.(type) {
		case string:
			return strings.Compare(x, y), true
		case time.Time:
			if t, err := parseTime(x, ""); err == nil {
				return t.Compare(y), true
			}
		}
	case time.Time:
		switch y := b.(type) {
		case time.Time:
			return x.Compare(y), true
		case string:
			if t, err := parseTime(y, ""); err == nil {
				return x.Compare(t), true
			}
		}
	case bool:
		if y, ok := b.(bool); ok && x == y {
			return 0, true
		}
		if _, ok := b.(bool); ok {
			return 1, true
		}
	}
	return 0, false
}

func cmpOrdered(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func equal(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if c, ok := compare(a, b); ok {
		return c == 0
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func toInt(v any) (int64, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case string:
		s := strings.TrimSpace(x)
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i, nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || f != math.Trunc(f) {
			return 0, fmt.Errorf("cannot cast %q to int", x)
		}
		return int64(f), nil
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, nil
		}
	case []byte:
		return toInt(string(x))
	}
	if f, ok := numeric(v); ok {
		if f != math.Trunc(f) || math.IsInf(f, 0) || math.IsNaN(f) {
			return 0, fmt.Errorf("cannot cast non-integral %v to int", v)
		}
		if i, ok := v.(int64); ok {
			return i, nil
		}
		return int64(f), nil
	}
	return 0, fmt.Errorf("cannot cast %T to int", v)
}

func toFloat(v any) (float64, error) {
	if f, ok := numeric(v); ok {
		return f, nil
	}
	switch x := v.(type) {
	case string:
		return strconv.ParseFloat(strings.TrimSpace(x), 64)
	case []byte:
		return strconv.ParseFloat(strings.TrimSpace(string(x)), 64)
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("cannot cast %T to float", v)
}

func toBool(v any) (bool, error) {
	switch x := v.(type) {
	case bool:
		return x, nil
	case string:
		return strconv.ParseBool(strings.TrimSpace(x))
	case []byte:
		return strconv.ParseBool(strings.TrimSpace(string(x)))
	}
	if f, ok := numeric(v); ok {
		return f != 0, nil
	}
	return false, fmt.Errorf("cannot cast %T to bool", v)
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func toTime(v any, layout string) (time.Time, error) {
	switch x := v.(type) {
	case time.Time:
		return x, nil
	case string:
		if layout == "unix" || layout == "unix_ms" {
			i, err := toInt(x)
			if err != nil {
				return time.Time{}, err
			}
			return unixTime(i, layout), nil
		}
		return parseTime(x, layout)
	case []byte:
		return toTime(string(x), layout)
	}
	if _, ok := numeric(v); ok {
		i, err := toInt(v)
		if err != nil {
			return time.Time{}, err
		}
		return unixTime(i, layout), nil
	}
	return time.Time{}, fmt.Errorf("cannot cast %T to time", v)
}

func unixTime(i int64, layout string) time.Time {
	if layout == "unix_ms" {
		return time.UnixMilli(i).UTC()
	}
	return time.Unix(i, 0).UTC()
}
