package auth

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	// The SQLite driver reads opencode 2.x's credential store, whose
	// credentials are rows. It is the driver the session store uses, and the
	// database is opened read-only here.
	_ "modernc.org/sqlite"
)

// sqliteHeader is the magic a SQLite database file begins with.
const sqliteHeader = "SQLite format 3\x00"

// opencodeDSN is the read-only DSN for the database at path.
//
// The path is percent-encoded the way a SQLite URI names its file, so a
// directory whose name carries ?, &, # or a space reads as one file, and not
// as the URI's parameters.
func opencodeDSN(path string) string {
	var escaped strings.Builder
	for _, b := range []byte(path) {
		switch {
		case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9',
			strings.IndexByte("-_.~/", b) >= 0:
			escaped.WriteByte(b)
		default:
			fmt.Fprintf(&escaped, "%%%02X", b)
		}
	}
	return "file:" + escaped.String() + "?mode=ro&_pragma=busy_timeout(5000)"
}

// opencodeDBFormat is the store opencode 2.x keeps its credentials in: one
// row per credential, in the SQLite database opencode owns.
//
// The database is opencode's, and opencode refreshes, adds and removes its
// credentials in it. poo reads it and never writes it, in the mode a
// read-only store (Credentials.ReadOnly) is the shared file read in. No lock
// is taken beside it: the database's own locking coordinates its writers,
// and the busy timeout waits a write in flight out.
type opencodeDBFormat struct{}

// name is the shape's own name, for a report to say which store it read.
func (opencodeDBFormat) name() string { return FormatOpencodeDB }

// credentials is never reached: a database has no top-level object to parse,
// and opencodeDBDocument reads its rows whole.
func (opencodeDBFormat) credentials(map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	return nil, fmt.Errorf("a SQLite database is not read as an object of credentials")
}

// neverWritten is true: the database is opencode's, and poo reads it and
// never writes it.
func (opencodeDBFormat) neverWritten() bool { return true }

// envelope is refused, by the same word the read-only store refuses.
func (opencodeDBFormat) envelope(map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	return nil, fmt.Errorf("opencode's database is never written by poo")
}

// marshal refuses, by the same word the envelope refuses.
func (opencodeDBFormat) marshal(path string, _ map[string]json.RawMessage) ([]byte, error) {
	return nil, fmt.Errorf("%s: opencode's database is never written by poo", path)
}

// isSQLiteFile reports whether the file at path begins with the magic a
// SQLite database file begins with. A file that is not there, or one that
// cannot be read, is not one.
func isSQLiteFile(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	head := make([]byte, len(sqliteHeader))
	if _, err := io.ReadFull(file, head); err != nil {
		return false
	}
	return string(head) == sqliteHeader
}

// opencodeDBDocument reads opencode's database into a document: the
// credentials its credential table holds, one per integration, projected into
// the entry spelling the other files use.
func opencodeDBDocument(path string) (document, error) {
	credentials, err := opencodeDBCredentials(path)
	if err != nil {
		return document{}, fmt.Errorf("%w: %s: %w", ErrStorage, path, err)
	}
	entries, err := projectOpencode(credentials)
	if err != nil {
		return document{}, fmt.Errorf("%w: %s: %w", ErrStorage, path, err)
	}
	return document{path: path, format: opencodeDBFormat{}, entries: entries}, nil
}

// opencodeDBCredentials reads the credential table opencode 2.x keeps: one
// credential's value per integration id.
//
// An integration holds a row per signed-in account, and the row with the
// active mark is the one opencode uses. A table whose rows carry no active
// mark — the mark is newer bookkeeping — is read as the most recently
// updated row, so the credential last touched is the one poo reads. A table
// without the newer columns is read for its ids and values alone. The rows
// are read in rowid order, so a tie is decided the same way every read
// decides it.
func opencodeDBCredentials(path string) (map[string]json.RawMessage, error) {
	// The database is opencode's: it is opened read-only, so a concurrent
	// opencode keeps its write lock, and the busy timeout waits out a write
	// in flight instead of failing the read.
	db, err := sql.Open("sqlite", opencodeDSN(path))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`select integration_id, value, active, time_updated from credential order by rowid`)
	if err != nil {
		rows, err = db.Query(`select integration_id, value, 0, 0 from credential order by rowid`)
		if err != nil {
			return nil, err
		}
	}
	defer rows.Close()
	type held struct {
		value   json.RawMessage
		active  bool
		updated int64
	}
	byID := map[string]held{}
	for rows.Next() {
		var id string
		var value []byte
		var active, updated sql.NullInt64
		if err := rows.Scan(&id, &value, &active, &updated); err != nil {
			return nil, err
		}
		candidate := held{value: json.RawMessage(value), active: active.Int64 != 0, updated: updated.Int64}
		current, ok := byID[id]
		if !ok || (candidate.active && !current.active) ||
			(candidate.active == current.active && candidate.updated >= current.updated) {
			byID[id] = candidate
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	credentials := make(map[string]json.RawMessage, len(byID))
	for id, h := range byID {
		credentials[id] = h.value
	}
	return credentials, nil
}
