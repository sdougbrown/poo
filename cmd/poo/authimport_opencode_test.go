package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/provider/auth"

	_ "modernc.org/sqlite"
)

// opencodeAccess is a JWT whose exp claim names the given moment, and whose
// account claim names the ChatGPT account — the token opencode's ChatGPT-plan
// grant carries.
func opencodeAccess(exp time.Time) string {
	claims, err := json.Marshal(map[string]any{
		"exp":                         float64(exp.Unix()),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-opencode"},
	})
	if err != nil {
		panic(err)
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	return header + "." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
}

// anOpencodeStore builds opencode 2.x's store at path: a SQLite database whose
// credential table holds the ChatGPT-plan grant opencode keeps under its
// "openai" integration.
func anOpencodeStore(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("creating opencode's data directory: %v", err)
	}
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
	value, err := json.Marshal(map[string]any{
		"type":     "oauth",
		"methodID": "chatgpt-headless",
		"access":   opencodeAccess(time.Now().Add(time.Hour)),
		"refresh":  "opencode-refresh",
		"expires":  time.Now().Add(time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("building the grant: %v", err)
	}
	_, err = db.Exec(fmt.Sprintf(
		`insert into credential values ('cred-0', 'openai', 'openai', '%s', '', '', 1, 0, 0)`, value))
	if err != nil {
		t.Fatalf("inserting the grant: %v", err)
	}
}

// TestTheAuthImportFallsBackToTheDefaultDataDirectory covers the fallback
// most machines take: no XDG_DATA_HOME, so the store is looked for in the
// data directory the home names.
func TestTheAuthImportFallsBackToTheDefaultDataDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", home)
	t.Setenv("OPENCODE_DB", "")
	db := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	anOpencodeStore(t, db)
	dir := t.TempDir()
	target := filepath.Join(dir, "auth.json")
	settings := authSettings(t, dir, target)

	out := captureStdout(t, func() {
		if code := run([]string{"auth", "import", "pi", "--settings", settings}); code != 0 {
			t.Errorf("poo auth import pi exited with %d", code)
		}
	})
	if !strings.Contains(out, db) {
		t.Errorf("the report is %q, want it to name the store in the home's data directory", out)
	}
}

// TestTheAuthImportPrefersPiOverOpencode covers the fallback's order: pi's
// file, when it is there, is the credential the import copies, even beside
// opencode's store.
func TestTheAuthImportPrefersPiOverOpencode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", home)
	t.Setenv("OPENCODE_DB", "")
	piDir := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatalf("creating pi's directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(piDir, "auth.json"), []byte(
		`{"openai-codex": {"type": "oauth", "access": "an-access-token-from-pi", "refresh": "pi-refresh", "expires": 4102444800000, "accountId": "acct-from-pi"}}`), 0o600); err != nil {
		t.Fatalf("writing pi's credential: %v", err)
	}
	anOpencodeStore(t, filepath.Join(home, ".local", "share", "opencode", "opencode.db"))
	dir := t.TempDir()
	target := filepath.Join(dir, "auth.json")
	settings := authSettings(t, dir, target)

	out := captureStdout(t, func() {
		if code := run([]string{"auth", "import", "pi", "--settings", settings}); code != 0 {
			t.Errorf("poo auth import pi exited with %d", code)
		}
	})
	for _, want := range []string{"pi's copy is stale"} {
		if !strings.Contains(out, want) {
			t.Errorf("the report is %q, want it to name %q", out, want)
		}
	}
	stored, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("reading poo's credential file: %v", err)
	}
	for _, want := range []string{"an-access-token-from-pi", "acct-from-pi", "pi-refresh"} {
		if !strings.Contains(string(stored), want) {
			t.Errorf("poo's file is\n%s\nwant it to hold pi's credential", stored)
		}
	}
}

// TestEveryFormatNamesItsOwner covers the report's owner: every shape the
// store reads is reported under the harness it belongs to, so a format added
// to the store is one the report names without a second list to keep in step.
func TestEveryFormatNamesItsOwner(t *testing.T) {
	for _, format := range []string{
		auth.FormatPoo, auth.FormatPi, auth.FormatCodex,
		auth.FormatOpencode, auth.FormatOpencodeDB,
	} {
		if owner := credentialOwnerOf(format); owner == "" {
			t.Errorf("the %s shape names no owner in the report", format)
		}
	}
	if owner := credentialOwnerOf("a-shape-nobody-named"); owner != "a-shape-nobody-named" {
		t.Errorf("an unnamed shape reported as %q, want its own name", owner)
	}
}

// TestTheAuthImportPrefersPiBesideARelocatedDatabase covers the order the
// relocated store joins: with OPENCODE_DB set and pi's file on the machine,
// pi's credential is the one copied, even though the relocated database is
// opencode's newest candidate.
func TestTheAuthImportPrefersPiBesideARelocatedDatabase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", home)
	t.Setenv("OPENCODE_DB", "channels/stable.db")
	piDir := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatalf("creating pi's directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(piDir, "auth.json"), []byte(
		`{"openai-codex": {"type": "oauth", "access": "an-access-token-from-pi", "refresh": "pi-refresh", "expires": 4102444800000, "accountId": "acct-from-pi"}}`), 0o600); err != nil {
		t.Fatalf("writing pi's credential: %v", err)
	}
	relocated := filepath.Join(home, "data", "opencode", "channels", "stable.db")
	anOpencodeStore(t, relocated)
	dir := t.TempDir()
	target := filepath.Join(dir, "auth.json")
	settings := authSettings(t, dir, target)

	out := captureStdout(t, func() {
		if code := run([]string{"auth", "import", "pi", "--settings", settings}); code != 0 {
			t.Errorf("poo auth import pi exited with %d", code)
		}
	})
	if strings.Contains(out, relocated) {
		t.Errorf("the report is %q, want it to name pi's file and not the relocated store", out)
	}
	stored, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("reading poo's credential file: %v", err)
	}
	if !strings.Contains(string(stored), "pi-refresh") {
		t.Errorf("poo's file is\n%s\nwant it to hold pi's credential", stored)
	}
}

// TestTheAuthImportFallsBackToOpencodeAuthJSON covers the last fallback:
// opencode 1.x's auth.json, holding the ChatGPT-plan grant under the
// integration id pi spells differently.
func TestTheAuthImportFallsBackToOpencodeAuthJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", home)
	t.Setenv("OPENCODE_DB", "")
	access := opencodeAccess(time.Now().Add(time.Hour))
	body := `{"openai": {"type": "oauth", "access": "` + access + `", "refresh": "opencode-refresh", "expires": 4102444800000}}`
	if err := os.MkdirAll(filepath.Join(home, ".local", "share", "opencode"), 0o700); err != nil {
		t.Fatalf("creating opencode's data directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".local", "share", "opencode", "auth.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("writing opencode's auth.json: %v", err)
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "auth.json")
	settings := authSettings(t, dir, target)

	out := captureStdout(t, func() {
		if code := run([]string{"auth", "import", "pi", "--settings", settings}); code != 0 {
			t.Errorf("poo auth import pi exited with %d", code)
		}
	})
	for _, want := range []string{"acct-opencode", "opencode's copy is stale"} {
		if !strings.Contains(out, want) {
			t.Errorf("the report is %q, want it to name %q", out, want)
		}
	}
}

// TestTheAuthImportFollowsTheRelocatedDatabase covers the override opencode
// itself reads: OPENCODE_DB relocates the store, absolutely or under the data
// directory, and the fallback follows it there.
func TestTheAuthImportFollowsTheRelocatedDatabase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", home)
	t.Setenv("OPENCODE_DB", "channels/stable.db")
	relocated := filepath.Join(home, "data", "opencode", "channels", "stable.db")
	anOpencodeStore(t, relocated)
	dir := t.TempDir()
	target := filepath.Join(dir, "auth.json")
	settings := authSettings(t, dir, target)

	out := captureStdout(t, func() {
		if code := run([]string{"auth", "import", "pi", "--settings", settings}); code != 0 {
			t.Errorf("poo auth import pi exited with %d", code)
		}
	})
	if !strings.Contains(out, relocated) {
		t.Errorf("the report is %q, want it to name the relocated store", out)
	}
}

// TestTheAuthImportFallsBackToOpencode covers the fallback: a home with no pi
// credential, but opencode's database in its data directory, imports the
// ChatGPT-plan grant opencode holds under its own id, and nothing opencode
// holds is changed.
func TestTheAuthImportFallsBackToOpencode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", home)
	t.Setenv("OPENCODE_DB", "")
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	db := filepath.Join(data, "opencode", "opencode.db")
	anOpencodeStore(t, db)
	dir := t.TempDir()
	target := filepath.Join(dir, "auth.json")
	settings := authSettings(t, dir, target)

	out := captureStdout(t, func() {
		if code := run([]string{"auth", "import", "pi", "--settings", settings}); code != 0 {
			t.Errorf("poo auth import pi exited with %d", code)
		}
	})
	for _, want := range []string{db, target, "acct-opencode"} {
		if !strings.Contains(out, want) {
			t.Errorf("the report is %q, want it to name %q", out, want)
		}
	}
	stored, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("reading poo's credential file: %v", err)
	}
	for _, want := range []string{"version: 1", "openai-codex:", "opencode-refresh", "acct-opencode"} {
		if !strings.Contains(string(stored), want) {
			t.Errorf("poo's file is\n%s\nwant it to hold %q", stored, want)
		}
	}
}
