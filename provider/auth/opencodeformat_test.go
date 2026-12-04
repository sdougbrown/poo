package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sdougbrown/poo/provider/auth"
)

// anOpencodeFile is opencode 1.x's auth.json: one credential per integration,
// under the integration id. The ChatGPT-plan grant sits under "openai", and
// the console key under "opencode-go".
func anOpencodeFile(t *testing.T, body string) string {
	t.Helper()
	return authFile(t, body)
}

// opencodeBody is an auth.json whose entries cover the projections: an api
// key spelled opencode's way, a ChatGPT-plan oauth grant, a console key, and
// an oauth grant of a method poo does not project.
const opencodeBody = `{
  "anthropic": {"type": "api", "key": "sk-ant-opencode"},
  "openai": {"type": "oauth", "access": "%s", "refresh": "opencode-refresh", "expires": %d},
  "opencode-go": {"type": "api", "key": "oc_opencode-console"},
  "google": {"type": "oauth", "access": "a-gemini-token", "refresh": "gemini-refresh", "expires": 4102444800000, "methodID": "google-cloud"}
}`

// TestTheOpencodeFileIsReadAsItsOwnShape covers the read of opencode 1.x's
// auth.json: it is its own format, and the ChatGPT-plan grant is the
// credential the Codex provider reads.
func TestTheOpencodeFileIsReadAsItsOwnShape(t *testing.T) {
	life := clock().Add(time.Hour).UnixMilli()
	path := anOpencodeFile(t, fmt.Sprintf(opencodeBody, codexAccess(clock().Add(time.Hour)), life))

	status, err := (auth.Credentials{Path: path, Now: clock}).Status(auth.Codex)
	if err != nil {
		t.Fatalf("opencode's auth.json did not read: %v", err)
	}
	if status.Format != auth.FormatOpencode {
		t.Errorf("the file read as format %q, want %q", status.Format, auth.FormatOpencode)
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

// TestTheOpencodeEntriesAreProjected covers the projection: an api credential
// is spelled the way the other files spell one, and the two credentials poo's
// own providers read are stored under those providers' ids.
func TestTheOpencodeEntriesAreProjected(t *testing.T) {
	life := clock().Add(time.Hour).UnixMilli()
	path := anOpencodeFile(t, fmt.Sprintf(opencodeBody, codexAccess(clock().Add(time.Hour)), life))

	entries, err := auth.Entries(path)
	if err != nil {
		t.Fatalf("reading opencode's auth.json: %v", err)
	}
	var anthropic, codex, console, google struct {
		Type    string `json:"type"`
		Key     string `json:"key"`
		Access  string `json:"access"`
		Refresh string `json:"refresh"`
	}
	if err := json.Unmarshal(entries["anthropic"], &anthropic); err != nil {
		t.Fatalf("the anthropic entry did not read: %v", err)
	}
	if anthropic.Type != "api_key" || anthropic.Key != "sk-ant-opencode" {
		t.Errorf("the anthropic entry is %+v, want the key spelled as the other files spell one", anthropic)
	}
	if err := json.Unmarshal(entries["openai-codex"], &codex); err != nil {
		t.Fatalf("the openai-codex entry did not read: %v", err)
	}
	if codex.Access == "" || codex.Refresh != "opencode-refresh" {
		t.Errorf("the openai-codex entry is %+v, want the token pair the openai entry holds", codex)
	}
	if _, held := entries["openai"]; held {
		t.Error("the openai entry was kept under opencode's id beside the projection")
	}
	if err := json.Unmarshal(entries["opencode"], &console); err != nil {
		t.Fatalf("the opencode entry did not read: %v", err)
	}
	if console.Type != "api_key" || console.Key != "oc_opencode-console" {
		t.Errorf("the opencode entry is %+v, want the console key under poo's provider id", console)
	}
	if _, held := entries["opencode-go"]; held {
		t.Error("the opencode-go entry was kept under opencode's id beside the projection")
	}
	if err := json.Unmarshal(entries["google"], &google); err != nil {
		t.Fatalf("the google entry did not read: %v", err)
	}
	if google.Access != "a-gemini-token" {
		t.Errorf("the google entry is %+v, want the grant kept under opencode's id", google)
	}
}

// TestAnOpencodeFileIsNeverWritten covers the refusal a foreign store is
// written with: no sign-in, no import, no logout, and no refresh without the
// read-only mode.
func TestAnOpencodeFileIsNeverWritten(t *testing.T) {
	life := clock().Add(time.Hour).UnixMilli()
	path := anOpencodeFile(t, fmt.Sprintf(opencodeBody, codexAccess(clock().Add(time.Hour)), life))
	before, _ := os.ReadFile(path)

	writable := auth.Credentials{Path: path, Now: clock}
	if _, err := writable.Set(context.Background(), auth.OllamaCloud, auth.Credential{Kind: auth.KindAPIKey, Key: "k"}, true); !errors.Is(err, auth.ErrForeignFile) {
		t.Errorf("the write failed with %v, want %v", err, auth.ErrForeignFile)
	}
	if _, err := writable.Refresh(context.Background(), auth.Codex); !errors.Is(err, auth.ErrForeignFile) {
		t.Errorf("the refresh failed with %v, want %v", err, auth.ErrForeignFile)
	}

	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Errorf("the file was rewritten:\n%s", after)
	}
}

// TestAnOpencodeTokenIsReadWithoutATrade covers the read-only access: the
// token the file holds is the token the caller gets, and no endpoint is asked
// to trade what poo does not own.
func TestAnOpencodeTokenIsReadWithoutATrade(t *testing.T) {
	life := clock().Add(time.Hour).UnixMilli()
	path := anOpencodeFile(t, fmt.Sprintf(opencodeBody, codexAccess(clock().Add(time.Hour)), life))
	endpoint := anUnusedEndpoint(t)

	token, err := (auth.Credentials{Path: path, ReadOnly: true, TokenURL: endpoint.URL, Now: clock}).
		Access(context.Background(), auth.Codex)
	if err != nil {
		t.Fatalf("the read-only access failed: %v", err)
	}
	if token.Access != codexAccess(clock().Add(time.Hour)) {
		t.Errorf("the access got %q, want the token the file holds", token.Access)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("the file's directory holds %d entries, want the auth.json alone — no lock beside it", len(entries))
	}
}

// TestAnExpiredOpencodeTokenIsReportedAsReadOnly covers the failure that has
// no retry: a read-only credential past its expiry is ErrReadOnly, and the
// endpoint is never asked.
func TestAnExpiredOpencodeTokenIsReportedAsReadOnly(t *testing.T) {
	life := clock().Add(-time.Minute).UnixMilli()
	path := anOpencodeFile(t, fmt.Sprintf(opencodeBody, codexAccess(clock().Add(-time.Minute)), life))
	endpoint := anUnusedEndpoint(t)

	_, err := (auth.Credentials{Path: path, ReadOnly: true, TokenURL: endpoint.URL, Now: clock}).
		Access(context.Background(), auth.Codex)
	if !errors.Is(err, auth.ErrReadOnly) {
		t.Errorf("the access failed with %v, want %v", err, auth.ErrReadOnly)
	}
}
