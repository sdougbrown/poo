package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/provider/auth"
)

// authImportOptions are the flags of `poo auth import`.
type authImportOptions struct {
	sharedFlags
	// force replaces a credential poo's file already holds, without asking.
	force bool
	// from names the file the credential is copied out of.
	from string
}

// bind reads the import command's flags out of a parsed invocation.
func (o *authImportOptions) bind(inv clicontract.Invocation) {
	o.sharedFlags.bind(inv)
	o.force = inv.Bools["force"]
	o.from = inv.Flags["from"]
}

// handleAuthImportPi executes `poo auth import pi`.
//
// The command copies the Codex credential another harness's file holds into
// poo's own file, once. It is a one-way door, and it says so: a refresh rotates
// the refresh token, so from poo's first refresh the other copy is stale, and
// the other harness's own refresh would invalidate poo's. One refresher per
// credential is the rule; this is how an operator picks which.
func handleAuthImportPi(ctx context.Context, inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	var o authImportOptions
	o.bind(inv)
	settingsPaths, settings, err := resolveSettings(o.settingsFile, "", o.strictSettings)
	if err != nil {
		fmt.Fprintf(stderr, "poo auth import: %v\n", err)
		return exit{usageExitCode}
	}
	settingsPath := singleSettingsPath(settingsPaths)
	reportSettingsWarnings(stderr, "poo auth import", settings)
	target, err := pooCredentialFile(settingsPath, settings)
	if err != nil {
		fmt.Fprintf(stderr, "poo auth import: %v\n", err)
		return exit{usageExitCode}
	}
	source, err := sourceCredentialFile(settingsPath, settings, o.from)
	if err != nil {
		fmt.Fprintf(stderr, "poo auth import: %v\n", err)
		return exit{usageExitCode}
	}
	if source == "" {
		fmt.Fprintln(stderr, "poo auth import: no pi or opencode credential file was found: name it with --from or pi_auth_file")
		return exit{usageExitCode}
	}
	if sameFile(source, target) {
		fmt.Fprintf(stderr, "poo auth import: %s is the file poo reads: there is nothing to copy\n", source)
		return exit{usageExitCode}
	}
	entry, owner, err := readSourceCredential(source)
	if err != nil {
		fmt.Fprintf(stderr, "poo auth import: %v\n", err)
		return exit{operationalExitCode}
	}
	poo := auth.Credentials{Path: target, ReadOnly: settings.AuthReadonlyEnabled()}
	// The refusal comes before the copy, not after it: an operator who answers
	// the replace prompt for a write that cannot happen is one the mode was
	// meant to spare.
	if poo.ReadOnly {
		fmt.Fprintf(stderr, "poo auth import: %v\n", fmt.Errorf("%w: poo does not write it", auth.ErrReadOnly))
		return exit{operationalExitCode}
	}
	mayReplace, failed := replace(poo, auth.Codex, o.force, "poo auth import", nil, stderr)
	if failed {
		return exit{operationalExitCode}
	}
	// The copy records the client pi's grant belongs to, so the credential says where it came
	// from instead of relying on a default: from here poo refreshes pi's grant as pi does. A
	// source that records a client of its own keeps it — the grant is what decides.
	if entry.ClientID == "" {
		entry.ClientID = auth.DefaultClientID
	}
	if entry.TokenURL == "" {
		entry.TokenURL = auth.DefaultTokenURL
	}
	status, err := poo.Set(ctx, auth.Codex, entry, mayReplace)
	if err != nil {
		fmt.Fprintf(stderr, "poo auth import: %v\n", err)
		return exit{operationalExitCode}
	}
	fmt.Fprintf(stdout, "Copied the %s credential from %s to %s.\n", status.Provider, source, status.Path)
	fmt.Fprintf(stdout, "It is signed in as %s and expires %s.\n", status.AccountID, status.Expires.UTC().Format("2006-01-02 15:04 MST"))
	// The copy is only worth making if poo reads it. A settings file that names no
	// auth_file still resolves to whatever credential file was there first, and that
	// is the file the copy was taken from.
	if reads := settings.CredentialFile(); reads != "" && !sameFile(reads, status.Path) {
		fmt.Fprintf(stdout, "\nThe settings still resolve the credential to %s. Point poo at the copy:\n  auth_file: %s\n", reads, status.Path)
	}
	fmt.Fprintf(stdout, `
From here poo owns the refresh. A refresh rotates the refresh token, so:
  - %[1]s's copy is stale from poo's first refresh, and
  - if %[1]s refreshes first, poo's credential stops working.
Run one of them, not both. `+"`poo auth status`"+` says which file poo reads.
`, owner)
	return exit{}
}

// pooCredentialFile is the file poo writes: the one auth_file names, and otherwise
// poo's own in the user's config directory.
//
// It is answered apart from the file the settings resolve the credential to: that
// resolution is what a session reads, and after an import it may be either tool's
// file. The import writes poo's.
func pooCredentialFile(settingsPath string, settings *config.Settings) (string, error) {
	if settings.AuthFile != "" {
		return config.ResolveSettingPath(settingsPath, settings.AuthFile)
	}
	return config.DefaultAuthFile()
}

// sourceCredentialFile is the file the credential is read from: the one --from
// names, then the one pi_auth_file names, and otherwise the first of the
// other harnesses' own default locations that is there.
func sourceCredentialFile(settingsPath string, settings *config.Settings, from string) (string, error) {
	named := from
	if named == "" {
		named = settings.PiAuthFile
	}
	if named != "" {
		path, err := config.ResolveSettingPath(settingsPath, named)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("%s is not there: %w", path, err)
		}
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("the home directory cannot be resolved: %w", err)
	}
	for _, source := range defaultCredentialSources(home) {
		if _, err := os.Stat(source.path); err == nil {
			return source.path, nil
		}
	}
	return "", nil
}

// aCredentialSource is one default location a credential may sit in.
type credentialSource struct {
	path string
}

// defaultCredentialSources are the credential files the other harnesses keep
// in their own default locations, in the order the import falls back to them:
// pi's auth.json, then opencode's database — the one OPENCODE_DB relocates,
// resolved the way opencode resolves it — then opencode's database in its
// data directory, then opencode 1.x's auth.json there.
//
// opencode's data directory follows XDG_DATA_HOME, the way opencode's own
// paths do; a value that is not an absolute path is ignored, the way the XDG
// base-directory spec reads one.
func defaultCredentialSources(home string) []credentialSource {
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" || !filepath.IsAbs(data) {
		data = filepath.Join(home, ".local", "share")
	}
	opencode := filepath.Join(data, "opencode")
	sources := []credentialSource{
		{filepath.Join(home, ".pi", "agent", "auth.json")},
		{filepath.Join(opencode, "opencode.db")},
		{filepath.Join(opencode, "auth.json")},
	}
	if relocated := os.Getenv("OPENCODE_DB"); relocated != "" {
		path := relocated
		if !filepath.IsAbs(path) {
			path = filepath.Join(opencode, path)
		}
		// Pi stays first: the relocated database joins opencode's own two
		// candidates, and does not displace the harness before them.
		sources = append(sources[:1], append([]credentialSource{{path}}, sources[1:]...)...)
	}
	return sources
}

// readSourceCredential reads the Codex credential out of the file another
// harness keeps.
//
// The package that keeps a credential reads it: the entry's fields and its oauth rule are
// one thing, and a second decoder here would be a copy that a field added to the format
// would not reach.
//
// The second return names the harness the file belongs to, which the report
// does: the refresh lifecycle the copy orphans is that harness's. The shape
// the file was read as names it, so a file named with --from reports the
// harness that wrote it, and not the flag that named it. One read answers for
// the entry and the shape both.
func readSourceCredential(path string) (auth.Credential, string, error) {
	entry, format, err := (auth.Credentials{Path: path}).ReadFormat(auth.Codex)
	if err != nil {
		return auth.Credential{}, "", err
	}
	return entry, credentialOwnerOf(format), nil
}

// credentialOwner is the rename a credential file's shape takes in the
// report, where the shape's own name does not say its harness. A shape
// whose name says its harness is reported under that name, so a format
// added later is one the report names without a second list to keep in
// step.
var credentialOwner = map[string]string{
	auth.FormatCodex:      "the Codex CLI",
	auth.FormatOpencodeDB: "opencode",
}

// credentialOwnerOf is the harness a shape belongs to, as the report names it.
func credentialOwnerOf(format string) string {
	if owner, renamed := credentialOwner[format]; renamed {
		return owner
	}
	return format
}

// sameFile reports whether two paths name one file.
func sameFile(first, second string) bool {
	if first == second {
		return true
	}
	one, err := os.Stat(first)
	if err != nil {
		return false
	}
	two, err := os.Stat(second)
	if err != nil {
		return false
	}
	return os.SameFile(one, two)
}
