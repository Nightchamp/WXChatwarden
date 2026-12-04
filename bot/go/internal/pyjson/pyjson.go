// Package pyjson reads and writes JSON exactly as Python's json module
// does, so files and database columns written by the Go bot are
// byte-identical to the Python bot's: key order is kept, floats use
// Python's repr, and non-ASCII text is written as-is (ensure_ascii=False)
// or escaped (ensure_ascii=True).
package pyjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Object is a JSON object that remembers key order, like a Python dict.
type Object struct {
	Keys   []string
	Values map[string]any
}

// NewObject returns an empty ordered object.
func NewObject() *Object { return &Object{Values: map[string]any{}} }

// Set assigns a key, appending it when new (dict[key] = value).
func (o *Object) Set(key string, value any) *Object {
	if _, ok := o.Values[key]; !ok {
		o.Keys = append(o.Keys, key)
	}
	o.Values[key] = value
	return o
}

// Get is dict.get(key).
func (o *Object) Get(key string) (any, bool) {
	v, ok := o.Values[key]
	return v, ok
}

// Copy is dict(o): a shallow copy keeping key order.
func (o *Object) Copy() *Object {
	c := &Object{Keys: append([]string(nil), o.Keys...), Values: make(map[string]any, len(o.Values))}
	for k, v := range o.Values {
		c.Values[k] = v
	}
	return c
}

// Delete is dict.pop(key, None).
func (o *Object) Delete(key string) {
	if _, ok := o.Values[key]; !ok {
		return
	}
	delete(o.Values, key)
	for i, k := range o.Keys {
		if k == key {
			o.Keys = append(o.Keys[:i], o.Keys[i+1:]...)
			break
		}
	}
}

// Float is a value Python holds as a float (written with repr()).
type Float float64

// Options mirror json.dumps arguments.
type Options struct {
	Indent      int  // indent=N; 0 means compact
	EnsureASCII bool // ensure_ascii
	SortKeys    bool
	// Separators default to (", ", ": ") without indent and
	// (",", ": ") with indent, like Python.
	ItemSep, KeySep string
}

// Dumps is json.dumps(v, ...).
func Dumps(v any, opt Options) (string, error) {
	var b strings.Builder
	if opt.ItemSep == "" {
		if opt.Indent > 0 {
			opt.ItemSep = ","
		} else {
			opt.ItemSep = ", "
		}
	}
	if opt.KeySep == "" {
		opt.KeySep = ": "
	}
	if err := encode(&b, v, opt, 0); err != nil {
		return "", err
	}
	return b.String(), nil
}

// MustDumps is Dumps that panics on unsupported values.
func MustDumps(v any, opt Options) string {
	s, err := Dumps(v, opt)
	if err != nil {
		panic(err)
	}
	return s
}

func newline(b *strings.Builder, opt Options, depth int) {
	if opt.Indent > 0 {
		b.WriteByte('\n')
		b.WriteString(strings.Repeat(" ", opt.Indent*depth))
	}
}

func encode(b *strings.Builder, v any, opt Options, depth int) error {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		writeString(b, x, opt.EnsureASCII)
	case json.Number:
		b.WriteString(x.String())
	case int:
		b.WriteString(strconv.Itoa(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case Float:
		b.WriteString(FloatRepr(float64(x)))
	case float64:
		b.WriteString(FloatRepr(x))
	case []any:
		return encodeList(b, len(x), func(i int) any { return x[i] }, opt, depth)
	case []string:
		return encodeList(b, len(x), func(i int) any { return x[i] }, opt, depth)
	case []map[string]any:
		return encodeList(b, len(x), func(i int) any { return x[i] }, opt, depth)
	case []*Object:
		return encodeList(b, len(x), func(i int) any { return x[i] }, opt, depth)
	case *Object:
		keys := x.Keys
		if opt.SortKeys {
			keys = append([]string(nil), keys...)
			sort.Strings(keys)
		}
		return encodeObject(b, keys, x.Values, opt, depth)
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return encodeObject(b, keys, x, opt, depth)
	case map[string]string:
		m := make(map[string]any, len(x))
		for k, s := range x {
			m[k] = s
		}
		return encode(b, m, opt, depth)
	default:
		return fmt.Errorf("pyjson: unsupported type %T", v)
	}
	return nil
}

func encodeList(b *strings.Builder, n int, at func(int) any, opt Options, depth int) error {
	if n == 0 {
		b.WriteString("[]")
		return nil
	}
	b.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(opt.ItemSep)
		}
		newline(b, opt, depth+1)
		if err := encode(b, at(i), opt, depth+1); err != nil {
			return err
		}
	}
	newline(b, opt, depth)
	b.WriteByte(']')
	return nil
}

func encodeObject(b *strings.Builder, keys []string, values map[string]any, opt Options, depth int) error {
	if len(keys) == 0 {
		b.WriteString("{}")
		return nil
	}
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(opt.ItemSep)
		}
		newline(b, opt, depth+1)
		writeString(b, k, opt.EnsureASCII)
		b.WriteString(opt.KeySep)
		if err := encode(b, values[k], opt, depth+1); err != nil {
			return err
		}
	}
	newline(b, opt, depth)
	b.WriteByte('}')
	return nil
}

func writeString(b *strings.Builder, s string, ascii bool) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20:
				fmt.Fprintf(b, `\u%04x`, r)
			case ascii && r > 0x7f:
				if r > 0xffff {
					r -= 0x10000
					fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
				} else {
					fmt.Fprintf(b, `\u%04x`, r)
				}
			case r == utf8.RuneError:
				b.WriteRune(r)
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// FloatRepr is Python's repr(float).
func FloatRepr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case math.IsNaN(f):
		return "NaN"
	}
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	s := strconv.FormatFloat(f, 'e', -1, 64) // d.ddddde±XX
	mant, expStr, _ := strings.Cut(s, "e")
	exp, _ := strconv.Atoi(expStr)
	neg := strings.HasPrefix(mant, "-")
	mant = strings.TrimPrefix(mant, "-")
	digits := strings.Replace(mant, ".", "", 1)
	sign := ""
	if neg {
		sign = "-"
	}
	if exp < -4 || exp >= 16 {
		m := digits[:1]
		if len(digits) > 1 {
			m += "." + digits[1:]
		}
		es := "+"
		if exp < 0 {
			es = "-"
			exp = -exp
		}
		return fmt.Sprintf("%s%se%s%02d", sign, m, es, exp)
	}
	if exp >= 0 {
		if len(digits) <= exp+1 {
			return sign + digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
		}
		return sign + digits[:exp+1] + "." + digits[exp+1:]
	}
	return sign + "0." + strings.Repeat("0", -exp-1) + digits
}

// Loads decodes JSON keeping object key order (as *Object) and numbers as
// json.Number, like Python's json.loads.
func Loads(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("pyjson: extra data")
	}
	return v, nil
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := NewObject()
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := kt.(string)
				if !ok {
					return nil, errors.New("pyjson: bad key")
				}
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				o.Set(key, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return o, nil
		case '[':
			list := []any{}
			for dec.More() {
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return list, nil
		}
	default:
		return t, nil
	}
	return nil, errors.New("pyjson: unexpected token")
}

// ToPlain converts *Object trees into map[string]any trees (losing order)
// for read-only use. Numbers stay json.Number.
func ToPlain(v any) any {
	switch x := v.(type) {
	case *Object:
		m := make(map[string]any, len(x.Keys))
		for _, k := range x.Keys {
			m[k] = ToPlain(x.Values[k])
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = ToPlain(e)
		}
		return out
	}
	return v
}

// IsInt reports whether a json.Number was written as an integer.
func IsInt(n json.Number) bool {
	return !strings.ContainsAny(n.String(), ".eE")
}
