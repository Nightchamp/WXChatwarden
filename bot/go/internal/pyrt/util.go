// Package pyrt holds the small runtime helpers the port needs to behave
// like the Python bot: logging, environment parsing, errors that carry a
// Python exception class name, Python value coercion (truthiness, str(),
// int()), and SQLite connections with the same pragmas.
package pyrt

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"wxchatwarden/bot/internal/pystr"
)

// envStr is os.environ.get(key, def): a set-but-empty variable stays "".
func EnvStr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

// envInt is int(os.environ.get(key, def)); invalid text falls back to def.
func EnvInt(key, def string) int {
	if n, ok := pystr.Atoi(EnvStr(key, def)); ok {
		return n
	}
	n, _ := pystr.Atoi(def)
	return n
}

// envIntLoose is config._env_int.
func EnvIntLoose(key string, def int) int {
	if n, ok := pystr.Atoi(EnvStr(key, fmt.Sprint(def))); ok {
		return n
	}
	return def
}

// envFloat is float(os.environ.get(key, def)).
func EnvFloat(key, def string) float64 {
	if f, ok := pystr.Atof(EnvStr(key, def)); ok {
		return f
	}
	f, _ := pystr.Atof(def)
	return f
}

// envOff is the common `env not in {"0","false","no","off"}` switch.
func EnvOn(key, def string) bool {
	return pystr.Truthy(EnvStr(key, def))
}

func MaxI(a int, rest ...int) int {
	for _, b := range rest {
		if b > a {
			a = b
		}
	}
	return a
}

func MinI(a int, rest ...int) int {
	for _, b := range rest {
		if b < a {
			a = b
		}
	}
	return a
}

func MaxF(a float64, rest ...float64) float64 {
	for _, b := range rest {
		if b > a {
			a = b
		}
	}
	return a
}

func MinF(a float64, rest ...float64) float64 {
	for _, b := range rest {
		if b < a {
			a = b
		}
	}
	return a
}

func OrStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func MustZone(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

// set is a Python set/frozenset of strings.
type Set map[string]bool

func StrSet(items ...string) Set {
	s := Set{}
	for _, it := range items {
		s[it] = true
	}
	return s
}

func (s Set) has(v string) bool { return s[v] }

func (s Set) sorted() []string {
	out := make([]string, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// namedPattern is one (label, compiled pattern) pair from a Python tuple.
var LogMu sync.Mutex

// logOutput receives every finished log line; tests replace it.
var LogOutput = func(line string) { os.Stdout.WriteString(line) }

// log is core.log: one "[bot] " line on stdout.
func Log(text string) {
	LogMu.Lock()
	defer LogMu.Unlock()
	LogOutput("[bot] " + text + "\n")
}

func logf(format string, args ...any) { Log(fmt.Sprintf(format, args...)) }

// repr is Python's repr() of a str.
func Repr(s string) string { return pystr.Repr(s) }

func Sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func Md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// now is time.time(); tests freeze it.
var Now = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }

var monoStart = time.Now()

// monotonic is time.monotonic().
var Monotonic = func() float64 { return time.Since(monoStart).Seconds() + 1000 }

func Strip(s string) string { return pystr.Strip(s) }

func plen(s string) int { return pystr.Len(s) }

func head(s string, n int) string { return pystr.Head(s, n) }

// joinSplit is " ".join(s.split()).
func joinSplit(s string) string { return pystr.JoinSplit(s) }

// pyBool renders a Python bool in f-strings.
func pyBool(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

func YesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// pyFloat formats a float like Python's str(float).
func pyFloat(f float64) string {
	if math.IsInf(f, 1) {
		return "inf"
	}
	if math.IsInf(f, -1) {
		return "-inf"
	}
	if math.IsNaN(f) {
		return "nan"
	}
	if f == math.Trunc(f) && math.Abs(f) < 1e16 {
		return fmt.Sprintf("%.1f", f)
	}
	s := fmt.Sprintf("%v", f)
	if strings.Contains(s, "e") {
		return pyExp(f)
	}
	return s
}

func pyExp(f float64) string {
	s := fmt.Sprintf("%g", f)
	s = strings.Replace(s, "e+0", "e+", 1)
	s = strings.Replace(s, "e-0", "e-", 1)
	return s
}

// f2 is f"{x:.2f}".
func F2(x float64) string { return fmt.Sprintf("%.2f", x) }

func ContainsStr(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func AnyIn(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func ErrName(err error) string {
	if err == nil {
		return ""
	}
	var n interface{ PyName() string }
	if errors.As(err, &n) {
		return n.PyName()
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "FileNotFoundError"
	case errors.Is(err, fs.ErrPermission):
		return "PermissionError"
	case errors.Is(err, fs.ErrExist):
		return "FileExistsError"
	case errors.Is(err, os.ErrDeadlineExceeded):
		return "TimeoutError"
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return "OSError"
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return "OSError"
	}
	if IsSQLiteError(err) {
		return "OperationalError"
	}
	return "RuntimeError"
}

// pyErr is an error carrying a Python exception class name for log lines.
type PyErr struct {
	Name string
	Msg  string
}

func (e *PyErr) Error() string  { return e.Msg }
func (e *PyErr) PyName() string { return e.Name }

func NewErr(name, format string, args ...any) error {
	return &PyErr{Name: name, Msg: fmt.Sprintf(format, args...)}
}

var goidCounter int64
var goidMu sync.Mutex

// goid stands in for threading.get_ident() in temporary file names.
func Goid() int64 {
	goidMu.Lock()
	defer goidMu.Unlock()
	goidCounter++
	return goidCounter
}

// printOut is Python's print() for lines that carry no "[bot] " prefix.
func PrintOut(format string, args ...any) {
	LogMu.Lock()
	defer LogMu.Unlock()
	if len(args) == 0 {
		LogOutput(format)
		return
	}
	LogOutput(fmt.Sprintf(format, args...))
}

// panicErr turns a recovered panic value into an error.
func PanicErr(r any) error {
	if err, ok := r.(error); ok {
		return err
	}
	return NewErr("RuntimeError", "%v", r)
}

// goRecover returns a launcher that runs f on its own goroutine and logs a
// panic instead of crashing the process, as a Python daemon thread prints
// its traceback and dies alone.
func GoRecover(label string) func(func()) {
	return func(f func()) {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					err := PanicErr(r)
					Log("[" + label + "] background_error=" + ErrName(err) + ": " + err.Error())
				}
			}()
			f()
		}()
	}
}

// FileExists reports whether path is an existing regular file.
func FileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
