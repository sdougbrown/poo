package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/provider/auth"
	"github.com/sdougbrown/poo/provider/catalog"
)

// defaultsFor resolves the settings the front door hands the flow.
func defaultsFor(t *testing.T) *config.Settings {
	t.Helper()
	settings, err := config.LoadDefaults()
	if err != nil {
		t.Fatalf("the defaults do not load: %v", err)
	}
	return settings
}

// noAmbientKeys empties the environment keys a provider's credential can
// be read from, so the catalog a test's flow sees is the one the test's
// own fixtures wake.
func noAmbientKeys(t *testing.T) {
	t.Helper()
	keys := []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY"}
	for _, provider := range auth.KeyProviders() {
		if provider.Env != "" {
			keys = append(keys, provider.Env)
		}
	}
	for _, key := range keys {
		t.Setenv(key, "")
	}
}

// acceptDefaults answers enough prompts with the empty line that every
// question left takes its default.
var acceptDefaults = strings.Repeat("\n", 8)

// chatRoleOf is the chat model the written configuration launches with.
func chatRoleOf(t *testing.T, path string) string {
	t.Helper()
	info, err := resolveStarterRole(path, "code", catalog.RoleChat)
	if err != nil {
		t.Fatalf("the chat role of %s does not resolve: %v", path, err)
	}
	return info.Name
}

// TestTheWelcomeFlowWritesTheSettings covers the front door a bare
// invocation takes when nothing is configured: it signs the operator in,
// asks for the model, the interface and the posture, and writes the files
// discovery finds on the next run.
func TestTheWelcomeFlowWritesTheSettings(t *testing.T) {
	isolatedConfigHome(t)
	noAmbientKeys(t)
	t.Setenv("POO_SETTINGS", "")
	withStdin(t, "1\n3\nollama-key\n1\n"+acceptDefaults)
	var stdout, stderr bytes.Buffer

	path, ok := runWelcome(defaultsFor(t), &stdout, &stderr)
	if !ok {
		t.Fatalf("the welcome flow did not finish; stderr: %s", stderr.String())
	}
	dir, err := config.UserConfigDir()
	if err != nil {
		t.Fatalf("the user config directory is not resolvable here: %v", err)
	}
	if path != filepath.Join(dir, "settings.yaml") {
		t.Errorf("the flow wrote %q, want settings.yaml in the user config directory", path)
	}
	for _, name := range []string{"settings.yaml", "roles.yaml", "profiles.yaml"} {
		if !strings.Contains(stdout.String(), filepath.Join(dir, name)) {
			t.Errorf("the flow's output is %q, want it to name %s", stdout.String(), name)
		}
	}
	for _, want := range []string{"poo roles", "poo docs", "roles.chat resolves to ollama-cloud/minimax-m3.1-flash"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("the flow's output is %q, want %q", stdout.String(), want)
		}
	}
	loaded, err := config.LoadStrict(path)
	if err != nil {
		t.Fatalf("the settings the flow wrote do not load: %v", err)
	}
	if loaded.UI != "tui" || loaded.Profile != "code" {
		t.Errorf("the loaded settings are ui %q profile %q, want the defaults the empty answers took", loaded.UI, loaded.Profile)
	}
	if got := chatRoleOf(t, path); got != "ollama-cloud/minimax-m3.1-flash" {
		t.Errorf("the chat role is %q, want the model the operator picked", got)
	}
}

// TestAWelcomeRecoversFromASignInWithNoChatModel covers the flow's dead
// end and its way out: a sign-in whose provider serves no chat turns
// writes no settings file, the flow asks for another sign-in, and the
// one after it finishes the setup the first could not.
func TestAWelcomeRecoversFromASignInWithNoChatModel(t *testing.T) {
	isolatedConfigHome(t)
	noAmbientKeys(t)
	t.Setenv("POO_SETTINGS", "")
	withStdin(t, "1\n7\ntypesafe-key\ny\n6\nopencode-key\n1\n"+acceptDefaults)
	var stdout, stderr bytes.Buffer

	path, ok := runWelcome(defaultsFor(t), &stdout, &stderr)
	if !ok {
		t.Fatalf("the flow did not finish after the re-sign-in; stderr: %s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "no model in the catalog serves chat") {
		t.Errorf("the flow's output is %q, want the no-chat-model refusal on the way", stderr.String())
	}
	if !strings.Contains(stderr.String(), "Sign in with another provider?") {
		t.Errorf("the flow's output is %q, want the offer of another sign-in", stderr.String())
	}
	if got := chatRoleOf(t, path); got != "opencode-anthropic/claude-haiku-5-5" {
		t.Errorf("the chat role is %q, want the model the second sign-in can run", got)
	}
}

// TestAWelcomeWithNoChatModelStopsWhenDeclined covers the other way out:
// an operator who declines the re-sign-in leaves with the credential
// they wrote and no settings file.
func TestAWelcomeWithNoChatModelStopsWhenDeclined(t *testing.T) {
	isolatedConfigHome(t)
	noAmbientKeys(t)
	t.Setenv("POO_SETTINGS", "")
	withStdin(t, "1\n7\ntypesafe-key\nn\n")
	var stdout, stderr bytes.Buffer

	if _, ok := runWelcome(defaultsFor(t), &stdout, &stderr); ok {
		t.Fatalf("the flow finished after the re-sign-in was declined")
	}
	if !strings.Contains(stderr.String(), "no model in the catalog serves chat") {
		t.Errorf("the flow's output is %q, want the no-chat-model refusal that stalls the flow", stderr.String())
	}
	dir, err := config.UserConfigDir()
	if err != nil {
		t.Fatalf("the user config directory is not resolvable here: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "settings.yaml")); !os.IsNotExist(err) {
		t.Errorf("the flow wrote a settings file on a declined re-sign-in")
	}
	path, err := config.DefaultAuthFile()
	if err != nil {
		t.Fatalf("the default credential file is not resolvable here: %v", err)
	}
	credential, err := auth.Credentials{Path: path}.Read(auth.Typesafe)
	if err != nil {
		t.Fatalf("the credential file holds no TypeSafe credential: %v", err)
	}
	if credential.Key != "typesafe-key" {
		t.Errorf("the stored TypeSafe credential is %q, want the key the sign-in wrote", credential.Key)
	}
}

// TestABareFrontDoorWithoutSettingsAsksForATerminal covers the front
// door's guard: a run with no settings and no terminal to ask on is
// refused with the commands that do the same work on their own, and no
// repl starts to fail a moment later.
func TestABareFrontDoorWithoutSettingsAsksForATerminal(t *testing.T) {
	isolatedConfigHome(t)
	t.Setenv("POO_SETTINGS", "")
	withStdin(t, "")

	code, stderr := runCLI(t)
	if code == 0 {
		t.Errorf("a bare invocation with nothing configured exited 0")
	}
	if !strings.Contains(stderr, "poo login") {
		t.Errorf("the refusal is %q, want it to name the command that signs in", stderr)
	}
	if strings.Contains(stderr, "Welcome to poo.") {
		t.Errorf("the refusal is %q, and the welcome flow ran without a terminal to ask on", stderr)
	}
}

// TestAFrontDoorWithSettingsSkipsTheWelcome covers the other side of the
// guard: a settings file that discovery finds launches the interface the
// settings name, and the welcome flow does not run. The refusal is the
// settings load's own, so a file that does not read is told apart from
// one that was never found.
func TestAFrontDoorWithSettingsSkipsTheWelcome(t *testing.T) {
	isolatedConfigHome(t)
	project := t.TempDir()
	// The key is a misspelling of one the settings have: a load that
	// refuses, not one that warns.
	settings := filepath.Join(project, "settings.json")
	if err := os.WriteFile(settings, []byte(`{"version":1,"sesssion":{"dir":"x"}}`), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}
	t.Setenv("POO_SETTINGS", settings)
	withStdin(t, "")

	code, stderr := runCLI(t)
	if code == 0 {
		t.Errorf("a bare invocation over a broken settings file exited 0")
	}
	if strings.Contains(stderr, "Welcome to poo.") {
		t.Errorf("the welcome flow ran over a settings file discovery found")
	}
	if !strings.Contains(stderr, "sesssion") {
		t.Errorf("the refusal is %q, want the load's own diagnostic", stderr)
	}
}

// storeCredential writes a credential into poo's own file, the state a
// `poo login` leaves behind.
func storeCredential(t *testing.T, provider auth.Provider, credential auth.Credential) {
	t.Helper()
	path, err := config.DefaultAuthFile()
	if err != nil {
		t.Fatalf("the default credential file is not resolvable here: %v", err)
	}
	credentials := auth.Credentials{Path: path}
	if _, err := credentials.Set(context.Background(), provider, credential, true); err != nil {
		t.Fatalf("writing the credential fixture: %v", err)
	}
}

// TestAWelcomeWithACredentialSkipsTheSignIn covers the shortcut the
// existing credential takes: an operator who ran `poo login` before their
// first run is not asked to sign in again. The flow proceeds from the
// credential that is there.
func TestAWelcomeWithACredentialSkipsTheSignIn(t *testing.T) {
	isolatedConfigHome(t)
	noAmbientKeys(t)
	t.Setenv("POO_SETTINGS", "")
	storeCredential(t, auth.Opencode, auth.Credential{Kind: auth.KindAPIKey, Key: "oc-key"})
	withStdin(t, "1\n1\n"+acceptDefaults)
	var stdout, stderr bytes.Buffer

	path, ok := runWelcome(defaultsFor(t), &stdout, &stderr)
	if !ok {
		t.Fatalf("the flow did not finish; stderr: %s", stderr.String())
	}
	if strings.Contains(stderr.String(), "Sign in with:") {
		t.Errorf("the flow's output is %q, and it asked for a sign-in the credential file already holds", stderr.String())
	}
	if got := chatRoleOf(t, path); got != "opencode-anthropic/claude-haiku-5-5" {
		t.Errorf("the chat role is %q, want the chat model the credential runs", got)
	}
}

// TestThePickerOffersOnlyModelsTheCredentialRuns covers the picker's two
// credential rungs: an api-key credential wakes the endpoints that read
// its provider's variable, and the Codex endpoint is offered only when
// the file holds the Codex credential of its own.
func TestThePickerOffersOnlyModelsTheCredentialRuns(t *testing.T) {
	// An OpenCode credential wakes the OpenCode endpoints, and nothing
	// else: not the Codex endpoint the file's existence alone would wake.
	t.Run("an api-key credential wakes its own endpoints", func(t *testing.T) {
		isolatedConfigHome(t)
		noAmbientKeys(t)
		t.Setenv("POO_SETTINGS", "")
		storeCredential(t, auth.Opencode, auth.Credential{Kind: auth.KindAPIKey, Key: "oc-key"})
		withStdin(t, "1\n1\n"+acceptDefaults)
		var stderr bytes.Buffer
		if _, ok := runWelcome(defaultsFor(t), io.Discard, &stderr); !ok {
			t.Fatalf("the flow did not finish; stderr: %s", stderr.String())
		}
		if strings.Contains(stderr.String(), "openai-codex/") {
			t.Errorf("the picker offered a Codex model the credential cannot run: %s", stderr.String())
		}
		if strings.Contains(stderr.String(), "claude-sonnet-4-5") {
			t.Errorf("the picker offered a hosted model no key wakes: %s", stderr.String())
		}
		if !strings.Contains(stderr.String(), "opencode/glm-5.3") {
			t.Errorf("the picker's output is %q, want the models the credential runs", stderr.String())
		}
	})

	// A Codex credential brings the Codex models back, and naming one
	// writes it as the chat role.
	t.Run("a Codex credential wakes the Codex endpoint", func(t *testing.T) {
		isolatedConfigHome(t)
		noAmbientKeys(t)
		t.Setenv("POO_SETTINGS", "")
		storeCredential(t, auth.Codex, auth.Credential{Access: "access", Refresh: "refresh", AccountID: "acc"})
		withStdin(t, "1\n1\n"+acceptDefaults)
		var stderr bytes.Buffer
		path, ok := runWelcome(defaultsFor(t), io.Discard, &stderr)
		if !ok {
			t.Fatalf("the flow did not finish with a Codex credential; stderr: %s", stderr.String())
		}
		if !strings.Contains(stderr.String(), "openai-codex/gpt-5.4-mini") {
			t.Errorf("the picker's output is %q, want the Codex models the credential runs", stderr.String())
		}
		if got := chatRoleOf(t, path); got != "openai-codex/gpt-5.4-mini" {
			t.Errorf("the chat role is %q, want the Codex model the operator picked", got)
		}
	})
}

// TestAWelcomeDoesNotClobberExistingSettings covers the create-not-clobber
// rule: a settings file that is already there is refused and left as the
// operator wrote it, not traded for the flow's answers.
func TestAWelcomeDoesNotClobberExistingSettings(t *testing.T) {
	isolatedConfigHome(t)
	noAmbientKeys(t)
	t.Setenv("POO_SETTINGS", "")
	storeCredential(t, auth.Opencode, auth.Credential{Kind: auth.KindAPIKey, Key: "oc-key"})
	dir, err := config.UserConfigDir()
	if err != nil {
		t.Fatalf("the user config directory is not resolvable here: %v", err)
	}
	path := filepath.Join(dir, config.SettingsFileName)
	operators := "{\n  \"version\": 1,\n  \"profile\": \"search\"\n}\n"
	if err := os.WriteFile(path, []byte(operators), 0o644); err != nil {
		t.Fatalf("writing the operator's settings: %v", err)
	}
	withStdin(t, "1\n1\n"+acceptDefaults)
	var stdout, stderr bytes.Buffer

	if _, ok := runWelcome(defaultsFor(t), &stdout, &stderr); ok {
		t.Fatalf("the flow finished over a settings file that was already there")
	}
	if !strings.Contains(stderr.String(), path) {
		t.Errorf("the flow's output is %q, want it to name the file that is already there", stderr.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the settings: %v", err)
	}
	if string(data) != operators {
		t.Errorf("the settings are now %q, want the operator's own, byte for byte", string(data))
	}
}

// TestAWelcomeRefusesWhatIsNotAnAnswer covers the answers the flow's
// prompts do not take: a word, a number outside the list, and an input
// that ends first. The flow stops where the answer failed, and no file is
// written.
func TestAWelcomeRefusesWhatIsNotAnAnswer(t *testing.T) {
	for name, tc := range map[string]struct{ input, want string }{
		"a word at the source":             {"later\n", "no model source was chosen"},
		"no answer at the source":          {"", "the input ended"},
		"a word at the sign-in":            {"1\nlater\n", "that is not one of the sign-ins"},
		"a number outside the sign-ins":    {"1\n10\n", "that is not one of the sign-ins"},
		"a word at the model picker":       {"1\n5\noc-key\nlater\n", "no model was chosen"},
		"a number outside the models":      {"1\n5\noc-key\n999\n", "no model was chosen"},
		"no answer at the model picker":    {"1\n5\noc-key\n", "the input ended"},
		"not an environment variable name": {"2\n\nsk-not-a-name\n", "not an environment variable name"},
	} {
		t.Run(name, func(t *testing.T) {
			isolatedConfigHome(t)
			noAmbientKeys(t)
			t.Setenv("POO_SETTINGS", "")
			withStdin(t, tc.input)
			var stdout, stderr bytes.Buffer
			if _, ok := runWelcome(defaultsFor(t), &stdout, &stderr); ok {
				t.Fatalf("the flow finished on %q; stderr: %s", tc.input, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("the flow's output is %q, want it to refuse with %q", stderr.String(), tc.want)
			}
			if strings.Contains(stderr.String(), "sk-not-a-name") {
				t.Errorf("the flow echoed a pasted key: %q", stderr.String())
			}
			dir, err := config.UserConfigDir()
			if err != nil {
				t.Fatalf("the user config directory is not resolvable here: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "settings.yaml")); !os.IsNotExist(err) {
				t.Errorf("the flow wrote a settings file on a refused answer")
			}
		})
	}
}
