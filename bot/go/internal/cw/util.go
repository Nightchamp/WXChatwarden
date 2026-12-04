// Package cw is the Go implementation of the bot. Each file mirrors one
// module of the Python package bot/chatwarden; names of module-level
// constants and helpers are kept from the Python source so the two can be
// read side by side.
package cw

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

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

// envStr is os.environ.get(key, def): a set-but-empty variable stays "".
func envStr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

// envInt is int(os.environ.get(key, def)); invalid text falls back to def.
func envInt(key, def string) int {
	if n, ok := pystr.Atoi(envStr(key, def)); ok {
		return n
	}
	n, _ := pystr.Atoi(def)
	return n
}

// envIntLoose is config._env_int.
func envIntLoose(key string, def int) int {
	if n, ok := pystr.Atoi(envStr(key, fmt.Sprint(def))); ok {
		return n
	}
	return def
}

// envFloat is float(os.environ.get(key, def)).
func envFloat(key, def string) float64 {
	if f, ok := pystr.Atof(envStr(key, def)); ok {
		return f
	}
	f, _ := pystr.Atof(def)
	return f
}

// envOff is the common `env not in {"0","false","no","off"}` switch.
func envOn(key, def string) bool {
	return pystr.Truthy(envStr(key, def))
}

func maxI(a int, rest ...int) int {
	for _, b := range rest {
		if b > a {
			a = b
		}
	}
	return a
}

func minI(a int, rest ...int) int {
	for _, b := range rest {
		if b < a {
			a = b
		}
	}
	return a
}

func maxF(a float64, rest ...float64) float64 {
	for _, b := range rest {
		if b > a {
			a = b
		}
	}
	return a
}

func minF(a float64, rest ...float64) float64 {
	for _, b := range rest {
		if b < a {
			a = b
		}
	}
	return a
}

func orStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func mustZone(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

// set is a Python set/frozenset of strings.
type set map[string]bool

func strSet(items ...string) set {
	s := set{}
	for _, it := range items {
		s[it] = true
	}
	return s
}

func (s set) has(v string) bool { return s[v] }

func (s set) sorted() []string {
	out := make([]string, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// namedPattern is one (label, compiled pattern) pair from a Python tuple.
type namedPattern struct {
	Name string
	Re   *pyre.Regexp
}

var logMu sync.Mutex

// logOutput receives every finished log line; tests replace it.
var logOutput = func(line string) { os.Stdout.WriteString(line) }

// log is core.log: one "[bot] " line on stdout.
func log(text string) {
	logMu.Lock()
	defer logMu.Unlock()
	logOutput("[bot] " + text + "\n")
}

func logf(format string, args ...any) { log(fmt.Sprintf(format, args...)) }

// repr is Python's repr() of a str.
func repr(s string) string { return pystr.Repr(s) }

func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// now is time.time(); tests freeze it.
var now = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }

var monoStart = time.Now()

// monotonic is time.monotonic().
var monotonic = func() float64 { return time.Since(monoStart).Seconds() + 1000 }

func strip(s string) string { return pystr.Strip(s) }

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

func yesNo(b bool) string {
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
func f2(x float64) string { return fmt.Sprintf("%.2f", x) }

func containsStr(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func anyIn(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func errName(err error) string {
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
	if isSQLiteError(err) {
		return "OperationalError"
	}
	return "RuntimeError"
}

// pyErr is an error carrying a Python exception class name for log lines.
type pyErr struct {
	name string
	msg  string
}

func (e *pyErr) Error() string  { return e.msg }
func (e *pyErr) PyName() string { return e.name }

func newErr(name, format string, args ...any) error {
	return &pyErr{name: name, msg: fmt.Sprintf(format, args...)}
}

var goidCounter int64
var goidMu sync.Mutex

// goid stands in for threading.get_ident() in temporary file names.
func goid() int64 {
	goidMu.Lock()
	defer goidMu.Unlock()
	goidCounter++
	return goidCounter
}

// printOut is Python's print() for lines that carry no "[bot] " prefix.
func printOut(format string, args ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	if len(args) == 0 {
		logOutput(format)
		return
	}
	logOutput(fmt.Sprintf(format, args...))
}

// panicErr turns a recovered panic value into an error.
func panicErr(r any) error {
	if err, ok := r.(error); ok {
		return err
	}
	return newErr("RuntimeError", "%v", r)
}

// goRecover returns a launcher that runs f on its own goroutine and logs a
// panic instead of crashing the process, as a Python daemon thread prints
// its traceback and dies alone.
func goRecover(label string) func(func()) {
	return func(f func()) {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					err := panicErr(r)
					log("[" + label + "] background_error=" + errName(err) + ": " + err.Error())
				}
			}()
			f()
		}()
	}
}
