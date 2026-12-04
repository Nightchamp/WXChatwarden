package pyrt

import (
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"modernc.org/sqlite"
)

// sqliteDSN builds a modernc DSN for a filesystem path, like
// sqlite3.connect(path, timeout=busy).
func SqliteDSN(path string, busyMS int, readOnly bool) string {
	p := filepath.ToSlash(path)
	u := &url.URL{Scheme: "file", Opaque: escapePath(p)}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout("+itoa(busyMS)+")")
	if readOnly {
		q.Add("mode", "ro")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func escapePath(p string) string {
	r := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")
	return r.Replace(p)
}

// openSQLite opens one connection the way sqlite3.connect(path) does
// (read-write, 5 s busy timeout). Callers close it when done.
func OpenSQLite(path string) (*sql.DB, error) {
	return OpenSQLiteBusy(path, 5000)
}

func OpenSQLiteBusy(path string, busyMS int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", SqliteDSN(path, busyMS, false))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func itoa(n int) string { return strconv.Itoa(n) }

// isSQLiteError reports an error raised by the SQLite driver (Python's
// sqlite3.OperationalError family, as the log lines name it).
func IsSQLiteError(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se)
}
