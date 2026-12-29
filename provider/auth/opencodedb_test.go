package auth_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/provider/auth"
)

// anOpencodeDB builds opencode 2.x's store: a SQLite database whose
// credential table holds one row per signed-in account, the way opencode
// writes it.
func anOpencodeDB(t *testing.T, rows ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("opening the database: %v", err)
	}
	defer db.Close()
	_, err = db.Exec(`create table credential (
		id text primary key,
		integration_id text,
		label text not null,
		value text not null,
		connector_id text,
		method_id text,
		active integer,
		time_created integer not null,
		time_updated integer not null
	)`)
	if err != nil {
		t.Fatalf("creating the credential table: %v", err)
	}
	for i, row := range rows {
		if _, err := db.Exec(fmt.Sprintf(
			`insert into credential values ('cred-%d', %s)`, i, row)); err != nil {
			t.Fatalf("inserting a credential row: %v", err)
		}
	}
	return path
}

// anOpencodeRow is one credential row: the integration id and the JSON the
// value column holds, followed by the active mark and the update time.
func anOpencodeRow(id, value string, active int, updated int64) string {
	return fmt.Sprintf(`'%s', '%s', '%s', '', '', %d, 0, %d`, id, id, value, active, updated)
}

// anOpencodeGrant is the ChatGPT-plan credential opencode keeps under its
// "openai" integration.
func anOpencodeGrant(t *testing.T, refresh string, life time.Duration) string {
	t.Helper()
	value, err := json.Marshal(map[string]any{
		"type":     "oauth",
		"methodID": "chatgpt-headless",
		"access":   codexAccess(clock().Add(life)),
		"refresh":  refresh,
		"expires":  clock().Add(life).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("building the grant: %v", err)
	}
	return string(value)
}

// TestTheOpencodeDatabaseIsReadAsItsOwnShape covers the read of opencode 2.x's
// store: it is its own format, and the ChatGPT-plan grant is the credential the
// Codex provider reads.
func TestTheOpencodeDatabaseIsReadAsItsOwnShape(t *testing.T) {
	path := anOpencodeDB(t,
		anOpencodeRow("openai", anOpencodeGrant(t, "db-refresh", time.Hour), 1, 100),
	)

	status, err := (auth.Credentials{Path: path, Now: clock}).Status(auth.Codex)
	if err != nil {
		t.Fatalf("opencode's database did not read: %v", err)
	}
	if status.Format != auth.FormatOpencodeDB {
		t.Errorf("the store read as format %q, want %q", status.Format, auth.FormatOpencodeDB)
	}
	if status.AccountID != "acct-codex" {
		t.Errorf("the credential names %q, want the account the token claims", status.AccountID)
	}
	if want := clock().Add(time.Hour); !status.Expires.Equal(want) {
		t.Errorf("the credential expires at %v, want the token's exp claim, %v", status.Expires, want)
	}
	if !status.Live {
		t.Error("a token with an hour left is reported expired")
	}
}

// TestTheActiveOpencodeCredentialIsTheOneRead covers the row the store answers
// with: an integration holds a row per signed-in account, and the row with the
// active mark is the one opencode uses. A row with no active mark is read as
// the newest one.
func TestTheActiveOpencodeCredentialIsTheOneRead(t *testing.T) {
	path := anOpencodeDB(t,
		anOpencodeRow("openai", anOpencodeGrant(t, "inactive-refresh", time.Hour), 0, 200),
		anOpencodeRow("openai", anOpencodeGrant(t, "active-refresh", time.Hour), 1, 100),
	)
	entries, err := auth.Entries(path)
	if err != nil {
		t.Fatalf("reading opencode's database: %v", err)
	}
	var codex struct {
		Refresh string `json:"refresh"`
	}
	if err := json.Unmarshal(entries["openai-codex"], &codex); err != nil {
		t.Fatalf("the openai-codex entry did not read: %v", err)
	}
	if codex.Refresh != "active-refresh" {
		t.Errorf("the credential read is the one refreshed by %q, want the active row's", codex.Refresh)
	}

	path = anOpencodeDB(t,
		anOpencodeRow("openai", anOpencodeGrant(t, "older-refresh", time.Hour), 0, 100),
		anOpencodeRow("openai", anOpencodeGrant(t, "newer-refresh", time.Hour), 0, 200),
	)
	entries, err = auth.Entries(path)
	if err != nil {
		t.Fatalf("reading opencode's database: %v", err)
	}
	if err := json.Unmarshal(entries["openai-codex"], &codex); err != nil {
		t.Fatalf("the openai-codex entry did not read: %v", err)
	}
	if codex.Refresh != "newer-refresh" {
		t.Errorf("the credential read is the one refreshed by %q, want the newest row's", codex.Refresh)
	}
}

// TestTheOpencodeDatabaseIsProjected covers the projection: the console key is
// the credential poo's opencode provider reads, and an api key is spelled the
// way the other files spell one.
func TestTheOpencodeDatabaseIsProjected(t *testing.T) {
	path := anOpencodeDB(t,
		anOpencodeRow("anthropic", `{"type":"key","key":"sk-ant-db"}`, 1, 100),
		anOpencodeRow("opencode-go", `{"type":"key","key":"oc_db-console"}`, 1, 100),
	)
	entries, err := auth.Entries(path)
	if err != nil {
		t.Fatalf("reading opencode's database: %v", err)
	}
	var anthropic, console struct {
		Type string `json:"type"`
		Key  string `json:"key"`
	}
	if err := json.Unmarshal(entries["anthropic"], &anthropic); err != nil {
		t.Fatalf("the anthropic entry did not read: %v", err)
	}
	if anthropic.Type != "api_key" || anthropic.Key != "sk-ant-db" {
		t.Errorf("the anthropic entry is %+v, want the key spelled as the other files spell one", anthropic)
	}
	if err := json.Unmarshal(entries["opencode"], &console); err != nil {
		t.Fatalf("the opencode entry did not read: %v", err)
	}
	if console.Type != "api_key" || console.Key != "oc_db-console" {
		t.Errorf("the opencode entry is %+v, want the console key under poo's provider id", console)
	}
}

// TestAnOpencodeDatabaseWithoutTheNewerColumnsIsRead covers the table an
// earlier opencode 2.x wrote: no active mark, no update time, so the query
// falls back to the ids and values alone.
func TestAnOpencodeDatabaseWithoutTheNewerColumnsIsRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("opening the database: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`create table credential (id text primary key, integration_id text, label text not null, value text not null)`); err != nil {
		t.Fatalf("creating the credential table: %v", err)
	}
	if _, err := db.Exec(fmt.Sprintf(
		`insert into credential values ('cred-0', 'openai', 'openai', '%s')`,
		anOpencodeGrant(t, "old-refresh", time.Hour))); err != nil {
		t.Fatalf("inserting the grant: %v", err)
	}
	entries, err := auth.Entries(path)
	if err != nil {
		t.Fatalf("reading opencode's database: %v", err)
	}
	var codex struct {
		Refresh string `json:"refresh"`
	}
	if err := json.Unmarshal(entries["openai-codex"], &codex); err != nil {
		t.Fatalf("the openai-codex entry did not read: %v", err)
	}
	if codex.Refresh != "old-refresh" {
		t.Errorf("the credential read is the one refreshed by %q, want the table's only row's", codex.Refresh)
	}
}

// TestTheOpencodeDatabasePathCarriesSpecialCharacters covers the URI the
// database is opened by: a directory whose name carries ?, &, # or a space
// reads as one file, and not as the URI's parameters.
func TestTheOpencodeDatabasePathCarriesSpecialCharacters(t *testing.T) {
	name := "a dir?with&special#chars"
	if runtime.GOOS == "windows" {
		// ? is illegal in an NTFS file name.
		name = "a dir&with#special chars"
	}
	dir := filepath.Join(t.TempDir(), name)
	path := anOpencodeDB(t,
		anOpencodeRow("openai", anOpencodeGrant(t, "db-refresh", time.Hour), 1, 100),
	)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("creating the directory: %v", err)
	}
	moved := filepath.Join(dir, "opencode.db")
	if err := os.Rename(path, moved); err != nil {
		t.Fatalf("moving the database: %v", err)
	}
	entries, err := auth.Entries(moved)
	if err != nil {
		t.Fatalf("reading opencode's database: %v", err)
	}
	if _, held := entries["openai-codex"]; !held {
		t.Errorf("the database read %v, want the openai-codex entry", entries)
	}
}

// TestAnOpencodeDatabaseIsNeverWritten covers the refusal a foreign store is
// written with: no sign-in, no import, no logout, and no refresh without the
// read-only mode.
func TestAnOpencodeDatabaseIsNeverWritten(t *testing.T) {
	path := anOpencodeDB(t,
		anOpencodeRow("openai", anOpencodeGrant(t, "db-refresh", time.Hour), 1, 100),
	)
	endpoint := anUnusedEndpoint(t)

	writable := auth.Credentials{Path: path, Now: clock, TokenURL: endpoint.URL}
	if _, err := writable.Set(context.Background(), auth.OllamaCloud, auth.Credential{Kind: auth.KindAPIKey, Key: "k"}, true); !errors.Is(err, auth.ErrForeignFile) {
		t.Errorf("the write failed with %v, want %v", err, auth.ErrForeignFile)
	}
	if _, err := writable.Refresh(context.Background(), auth.Codex); !errors.Is(err, auth.ErrForeignFile) {
		t.Errorf("the refresh failed with %v, want %v", err, auth.ErrForeignFile)
	}
	// No lock is taken beside a database poo does not own, and none is left
	// behind: the database's own locking is what coordinates its writers.
	rest, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("reading the database's directory: %v", err)
	}
	for _, entry := range rest {
		if strings.HasSuffix(entry.Name(), ".lock") {
			t.Errorf("a lock was left beside the database: %s", entry.Name())
		}
	}
}

// TestReadFormatAnswersTheEntryAndTheShapeTogether covers the read a copy
// makes: the credential and the name of the shape it was read as, in one load
// of the store.
func TestReadFormatAnswersTheEntryAndTheShapeTogether(t *testing.T) {
	path := anOpencodeDB(t,
		anOpencodeRow("openai", anOpencodeGrant(t, "db-refresh", time.Hour), 1, 100),
	)
	entry, format, err := (auth.Credentials{Path: path}).ReadFormat(auth.Codex)
	if err != nil {
		t.Fatalf("the read failed: %v", err)
	}
	if format != auth.FormatOpencodeDB {
		t.Errorf("the store read as format %q, want %q", format, auth.FormatOpencodeDB)
	}
	if entry.Refresh != "db-refresh" {
		t.Errorf("the credential read is the one refreshed by %q, want the store's", entry.Refresh)
	}
}

// TestAnOpencodeDatabaseTokenIsReadWithoutATrade covers the read-only access:
// the token the store holds is the token the caller gets, and no endpoint is
// asked to trade what poo does not own.
func TestAnOpencodeDatabaseTokenIsReadWithoutATrade(t *testing.T) {
	path := anOpencodeDB(t,
		anOpencodeRow("openai", anOpencodeGrant(t, "db-refresh", time.Hour), 1, 100),
	)
	endpoint := anUnusedEndpoint(t)

	token, err := (auth.Credentials{Path: path, ReadOnly: true, TokenURL: endpoint.URL, Now: clock}).
		Access(context.Background(), auth.Codex)
	if err != nil {
		t.Fatalf("the read-only access failed: %v", err)
	}
	if token.Access != codexAccess(clock().Add(time.Hour)) {
		t.Errorf("the access got %q, want the token the store holds", token.Access)
	}
	if _, err := os.Stat(path + ".lock"); err == nil {
		t.Error("a lock was left beside a database poo does not own")
	}
}
