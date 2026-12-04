package pyrt

import (
	"wxchatwarden/bot/internal/pyjson"

	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// GroupCfg is one groups.json entry (a Python dict).
type GroupCfg = map[string]any

// PyStr is Python's str() of a JSON-decoded value.
func PyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		return pyBool(x)
	case float64:
		return PyFloatRepr(x)
	case pyjson.Float:
		return PyFloatRepr(float64(x))
	case json.Number:
		return x.String()
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = pyReprValue(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, Repr(k)+": "+pyReprValue(x[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprint(v)
}

func pyReprValue(v any) string {
	if s, ok := v.(string); ok {
		return Repr(s)
	}
	return PyStr(v)
}

// PyFloatRepr is repr(float) for JSON numbers; integral JSON numbers decode
// to Python int, so they print without ".0".
func PyFloatRepr(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e18 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// Truthy is Python's bool(value) for JSON values.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case pyjson.Float:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// OrAny is Python's `a or b`.
func OrAny(a, b any) any {
	if Truthy(a) {
		return a
	}
	return b
}

// CfgString is str(cfg.get(key) or "").
func CfgString(cfg GroupCfg, key string) string {
	if cfg == nil {
		return ""
	}
	v := cfg[key]
	if !Truthy(v) {
		return ""
	}
	return PyStr(v)
}

// cfgMap returns cfg.get(key) when it is a dict, else nil.
func cfgMap(cfg GroupCfg, key string) map[string]any {
	if cfg == nil {
		return nil
	}
	m, _ := cfg[key].(map[string]any)
	return m
}

// cfgMapOrEmpty is cfg.get(key) or {} for dict values.
func cfgMapOrEmpty(cfg GroupCfg, key string) map[string]any {
	if m := cfgMap(cfg, key); m != nil {
		return m
	}
	return map[string]any{}
}

// isBool reports whether v is a JSON boolean and returns it.
func isBool(v any) (bool, bool) {
	b, ok := v.(bool)
	return b, ok
}

// Num returns v as float64 when it is a JSON number (not a bool).
func Num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case pyjson.Float:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

// PyInt is int(v) for JSON values; ok is false where Python raises.
func PyInt(v any) (int64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int64(x), true
	case pyjson.Float:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return int64(f), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return int64(f), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// PyFloatOf is float(v) for JSON values.
func PyFloatOf(v any) (float64, bool) {
	switch x := v.(type) {
	case pyjson.Float:
		return float64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

// SortedKeys returns a map's keys in Python insertion order when the map
// came from orderedJSON, else sorted.
func SortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// CopyMap is dict(m).
func CopyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// deepCopy copies a JSON value.
func deepCopy(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = deepCopy(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = deepCopy(e)
		}
		return out
	}
	return v
}
