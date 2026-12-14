package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/session"
)

// sessionsOptions are the flags of the sessions commands.
type sessionsOptions struct {
	sharedFlags
	// json prints the sessions as JSON.
	json bool
	// here limits the list to sessions working in the current directory
	// or its repository.
	here bool
	// profiles limits the list to these profile names.
	profiles []string
	// all lists every profile, not only the front-door profiles.
	all bool
	// olderThan is how old a session's last activity must be.
	olderThan int
	// keep is how many sessions the prune keeps.
	keep int
	// dryRun lists the sessions the prune would delete.
	dryRun bool
}

// bind reads the sessions flags out of a parsed invocation.
func (o *sessionsOptions) bind(inv clicontract.Invocation) {
	o.sharedFlags.bind(inv)
	o.json = inv.Bools["json"]
	o.here = inv.Bools["here"]
	o.profiles = nonEmpty(inv.Repeated["profiles"])
	o.all = inv.Bools["all"]
	o.olderThan = inv.Ints["older-than"]
	o.keep = inv.Ints["keep"]
	o.dryRun = inv.Bools["dry-run"]
}

// handleSessionsList executes `poo sessions list`.
func handleSessionsList(inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	var o sessionsOptions
	o.bind(inv)
	if inv.Supplied["profiles"] && len(o.profiles) == 0 {
		fmt.Fprintf(stderr, "poo sessions list: --profiles needs a profile name\n")
		return exit{usageExitCode}
	}
	if o.all && inv.Supplied["profiles"] {
		fmt.Fprintf(stderr, "poo sessions list: --all and --profiles are alternatives: give one\n")
		return exit{usageExitCode}
	}
	settings, err := o.settings("")
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions list: %v\n", err)
		return exit{usageExitCode}
	}
	store, err := o.openStore(settings)
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions list: %v\n", err)
		return exit{usageExitCode}
	}
	defer store.Close()

	var scope pathScope
	if o.here {
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "poo sessions list: %v\n", err)
			return exit{operationalExitCode}
		}
		scope = workingScope(cwd)
	}
	summaries, err := store.List(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions list: %v\n", err)
		return exit{operationalExitCode}
	}
	summaries = filterListings(summaries, o, settings, scope)
	if o.json {
		encoded, err := json.MarshalIndent(summaries, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "poo sessions list: %v\n", err)
			return exit{operationalExitCode}
		}
		fmt.Fprintln(stdout, string(encoded))
		return exit{}
	}
	writeListingTable(stdout, summaries)
	return exit{}
}

// writeListingTable prints the sessions as a table. The text cells run
// through the line filter, so a path or name carrying a tab or a control
// character cannot shift the columns or split a row.
func writeListingTable(stdout io.Writer, summaries []session.Listing) {
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tWORKDIR\tCREATED\tPROFILE\tRUNS\tREASON\tSIZE\tLOCKED")
	for _, summary := range summaries {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%d\t%t\n",
			sanitize.Line(summary.ID),
			sanitize.Line(summary.Name),
			sanitize.Line(summary.WorkingDir),
			summary.CreatedAt.Format(time.RFC3339),
			sanitize.Line(summary.Profile),
			summary.Runs,
			sanitize.Line(summary.LastReason),
			summary.Size,
			summary.Locked)
	}
	_ = w.Flush()
}

// handleSessionsPrune executes `poo sessions prune`.
//
// The policy is the settings' retention, and the flags change it. A
// prune with no policy at all deletes nothing and says so: the exit
// code is the store's no-policy code.
func handleSessionsPrune(inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	var o sessionsOptions
	o.bind(inv)
	if o.olderThan < 0 {
		fmt.Fprintf(stderr, "poo sessions prune: --older-than must not be negative\n")
		return exit{usageExitCode}
	}
	if o.keep < 0 {
		fmt.Fprintf(stderr, "poo sessions prune: --keep must not be negative\n")
		return exit{usageExitCode}
	}
	settings, err := o.settings("")
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions prune: %v\n", err)
		return exit{usageExitCode}
	}
	store, err := o.openStore(settings)
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions prune: %v\n", err)
		return exit{usageExitCode}
	}
	defer store.Close()

	policy := settings.RetentionPolicy()
	if o.olderThan > 0 {
		policy.MaxAge = time.Duration(o.olderThan) * 24 * time.Hour
	}
	if o.keep > 0 {
		policy.Keep = o.keep
	}
	policy.DryRun = o.dryRun

	result, err := store.Prune(context.Background(), policy)
	if err != nil {
		if errors.Is(err, session.ErrNoPolicy) {
			fmt.Fprintf(stderr, "poo sessions prune: there is no retention policy: the settings name none and the flags give none\n")
			return exit{usageExitCode}
		}
		fmt.Fprintf(stderr, "poo sessions prune: %v\n", err)
		return exit{operationalExitCode}
	}
	verb := "deleted"
	if policy.DryRun {
		verb = "would delete"
	}
	for _, summary := range result.Deleted {
		fmt.Fprintf(stdout, "%s %s\n", verb, summary.ID)
	}
	for _, summary := range result.Skipped {
		fmt.Fprintf(stderr, "poo sessions prune: skipped %s: another process holds its lock\n", summary.ID)
	}
	return exit{}
}

// openStore opens the store the sessions live in with the settings the
// caller already resolved.
func (o *sessionsOptions) openStore(settings *config.Settings) (*session.FileStore, error) {
	overrides, err := o.overrides()
	if err != nil {
		return nil, err
	}
	return openSessionStore(settings, overrides)
}

// filterListings narrows a listing to the filters the flags and the
// settings name. An explicit profile filter replaces the front-door
// default, and --all turns that default off.
func filterListings(summaries []session.Listing, o sessionsOptions, settings *config.Settings, scope pathScope) []session.Listing {
	var profiles map[string]bool
	switch {
	case len(o.profiles) > 0:
		profiles = make(map[string]bool, len(o.profiles))
		for _, name := range o.profiles {
			profiles[name] = true
		}
	case !o.all:
		profiles = frontDoorProfiles(settings)
	}
	if profiles == nil && !o.here {
		return summaries
	}
	out := make([]session.Listing, 0, len(summaries))
	for _, summary := range summaries {
		if profiles != nil && !profiles[summary.Profile] {
			continue
		}
		if o.here && !scope.matches(summary.WorkingDir) {
			continue
		}
		out = append(out, summary)
	}
	return out
}

// frontDoorProfiles are the profile names the two front doors run under.
func frontDoorProfiles(settings *config.Settings) map[string]bool {
	return map[string]bool{
		doorProfileName(settings, doorRepl): true,
		doorProfileName(settings, doorTUI):  true,
	}
}

// pathScope is what --here matches. Inside a repository it is the
// repository root; outside one it is the directory itself.
type pathScope struct {
	root string
	git  bool
}

// workingScope resolves the scope for dir: its repository root when dir
// lies inside one, and dir itself otherwise.
func workingScope(dir string) pathScope {
	dir = canonicalDir(dir)
	if root := nearestGitRoot(dir); root != "" {
		return pathScope{root: root, git: true}
	}
	return pathScope{root: dir}
}

// matches reports whether path belongs to the scope. A repository scope
// excludes a nested repository of its own, and a directory scope matches
// that directory alone.
func (s pathScope) matches(path string) bool {
	if path == "" || s.root == "" {
		return false
	}
	resolved := canonicalDir(path)
	if !s.git {
		return resolved == s.root
	}
	if !withinDir(resolved, s.root) {
		return false
	}
	return nearestGitRoot(resolved) == s.root
}

// nearestGitRoot returns the nearest ancestor of dir that holds a .git
// entry, or empty when dir is not inside a repository.
func nearestGitRoot(dir string) string {
	for current := canonicalDir(dir); ; {
		_, err := os.Stat(filepath.Join(current, ".git"))
		switch {
		case err == nil:
			return current
		case !os.IsNotExist(err):
			// A root the walk cannot read is not one it can name.
			return ""
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

// withinDir reports whether path is root or lies inside it.
func withinDir(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	rel, err := filepath.Rel(canonicalDir(root), canonicalDir(path))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// openSessionStore opens the store the sessions live in: the settings'
// directory, with the command line's override, and the leading ~
// expanded.
func openSessionStore(settings *config.Settings, overrides config.Overrides) (*session.FileStore, error) {
	dir, err := config.SessionDirectory(settings, overrides)
	if err != nil {
		return nil, err
	}
	return session.NewStore(dir)
}
