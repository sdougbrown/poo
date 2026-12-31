package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/internal/commands"
	"github.com/sdougbrown/poo/server/standard"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/ui/repl"
)

// door is the interactive interface a line opens: the repl or the tui. Each
// reads its own profile key before the one both share.
type door string

const (
	doorRepl door = "repl"
	doorTUI  door = "tui"
)

// replOptions selects the transport and session for either door.
type replOptions struct {
	serveOptions
	// door is the interface the line opens, which picks its profile key.
	door door
	// cont opens the newest session in the working directory.
	cont bool
	// resume names the session to open.
	resume             string
	attach, standalone bool
	server             string
	serverSupplied     bool
	processFlag        string
}

// bind reads the repl's flags out of a parsed invocation.
func (o *replOptions) bind(inv clicontract.Invocation) {
	o.serveOptions.bind(inv)
	o.cont = inv.Bools["continue"]
	o.resume = inv.Flags["resume"]
	o.serverSupplied = inv.Supplied["server"]
	o.attach = inv.Bools["attach"] || o.serverSupplied
	o.server = inv.Flags["server"]
	o.standalone = inv.Bools["standalone"]
	o.processFlag = processOnlyFlag(inv)
}

// handleRepl executes `poo repl`.
func handleRepl(inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	o := replOptions{door: doorRepl}
	o.bind(inv)
	session, code, ok := o.resolve(inv, "poo repl", stderr)
	if !ok {
		return code
	}
	return exit{repl.Run(repl.Options{
		ServerArgs:      session.serverArgs,
		StartServer:     session.startServer,
		Attached:        session.attached,
		ReconnectServer: session.reconnectServer,
		Continue:        session.cont,
		Profile:         session.profile,
		Model:           session.model,
		Mode:            session.mode,
		WorkingDir:      session.workingDir,
		VerifyResumeDir: session.verifyResumeDir,
		SettingsPath:    session.settingsPath,
		SessionDir:      session.sessionDir,
		ResumeID:        session.resumeID,
		HistoryFile:     historyPath(),
	})}
}

// doorSession is what a front door's line resolved to before its interface
// starts: what the server runs with, where the session works, and the session
// it reopens.
//
// Both front doors take the same flags and read the same settings, so the
// resolution is here once, and a line the repl refuses is the line the
// fullscreen interface refuses, in the same words.
type doorSession struct {
	attached             bool
	reconnectServer      string
	startServer          func([]string) (io.WriteCloser, io.ReadCloser, func() error, error)
	profile, model, mode string
	cont                 bool
	verifyResumeDir      bool
	// serverArgs is the argv the interface hands its server.
	serverArgs []string
	// workingDir is where the session's tools work.
	workingDir string
	// settingsPath is the settings file the line resolved, absolute,
	// empty when the line named none.
	settingsPath string
	// sessionDir is the session directory the line resolved, absolute,
	// empty when the line named none.
	sessionDir string
	// resumeID is the session the interface reopens, empty for a new one.
	resumeID string
	// copyScreen says what the fullscreen interface's drag copies: the
	// screen's rows rather than the source behind them, from ui_copy.
	copyScreen bool
}

// resolve reads a front door's line: the flags, the settings, the working
// directory and the session the line reopens.
//
// It writes its own refusal, prefixed with the door's name, and reports
// whether the line resolved. A store failure is operational rather than a
// refusal: the line the person typed is not at fault.
func (o *replOptions) resolve(inv clicontract.Invocation, name string, stderr io.Writer) (doorSession, exit, bool) {
	if err := o.transportConflict(); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return doorSession{}, exit{usageExitCode}, false
	}
	if !o.validate(name, stderr) {
		return doorSession{}, exit{usageExitCode}, false
	}
	// The conflict is a refusal about the line itself, so it comes
	// before the settings resolve: the front door refuses the same way,
	// and a settings error would hide the conflict.
	if o.cont && o.resume != "" {
		fmt.Fprintf(stderr, "%s: %v\n", name, errContinueResume)
		return doorSession{}, exit{usageExitCode}, false
	}
	if o.ephemeral && (o.cont || o.resume != "") {
		fmt.Fprintf(stderr, "%s: %v\n", name, errEphemeralResume)
		return doorSession{}, exit{usageExitCode}, false
	}

	workingDir, err := workingDirectory(o.workingDir)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return doorSession{}, exit{usageExitCode}, false
	}

	// The door resolves its settings once: the profile word, the
	// session it opens, and the exit hint's store flags read the same
	// document.
	settingsPath, settings, err := o.settingsResolved(workingDir)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return doorSession{}, exit{usageExitCode}, false
	}
	if o.mayAttach(settings) {
		session, err := o.connect(workingDir, settings)
		var u usageError
		switch {
		case err == nil:
			return session, exit{}, true
		case !o.requiresServer() && errors.Is(err, client.ErrServerNotRunning):
			fmt.Fprintln(stderr, "poo: server not running; starting standalone")
		case errors.Is(err, errProcessFlag), o.server != "" && errors.As(err, &u):
			fmt.Fprintf(stderr, "%s: %v\n", name, err)
			return doorSession{}, exit{usageExitCode}, false
		default:
			fmt.Fprintf(stderr, "%s: cannot attach: %v; start poo server or use --standalone\n", name, err)
			return doorSession{}, exit{operationalExitCode}, false
		}
	}
	overrides, err := o.overrides()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return doorSession{}, exit{usageExitCode}, false
	}
	sessionDir, err := config.SessionDirectory(settings, overrides)
	if err != nil {
		sessionDir = ""
	}
	serverArgs := o.serverArgs(inv, settings)
	resumeID, err := o.resumeID(workingDir, settings)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		// A store failure is operational: the line the person typed is
		// not at fault, and the same failure is operational on the
		// sessions commands. Every other refusal is a usage error.
		var storeErr *storeError
		if errors.As(err, &storeErr) {
			return doorSession{}, exit{operationalExitCode}, false
		}
		return doorSession{}, exit{usageExitCode}, false
	}
	if o.cont && resumeID == "" {
		fmt.Fprintf(stderr, "%s: no session to continue in %s\n", name, workingDir)
		return doorSession{}, exit{usageExitCode}, false
	}
	return doorSession{
		serverArgs: serverArgs, workingDir: workingDir, resumeID: resumeID,
		settingsPath: settingsPath, sessionDir: sessionDir,
		copyScreen: settings.UICopy == "screen",
	}, exit{}, true
}

func autoAttach(settings *config.Settings) bool {
	return settings.Server.AutoAttach != nil && *settings.Server.AutoAttach
}

func (o *replOptions) requiresServer() bool {
	return o.attach || os.Getenv(client.EnvServer) != ""
}

func (o *replOptions) mayAttach(settings *config.Settings) bool {
	return !o.standalone && (o.requiresServer() || autoAttach(settings))
}

var errProcessFlag = errors.New("cannot configure a running server; use --standalone or configure poo server")

func (o *replOptions) transportConflict() error {
	if o.serverSupplied && o.server == "" {
		return errors.New("--server requires a socket path")
	}
	if o.standalone && o.attach {
		return errors.New("--standalone conflicts with --attach or --server")
	}
	if !o.standalone && o.requiresServer() && o.processFlag != "" {
		return fmt.Errorf("--%s %w", o.processFlag, errProcessFlag)
	}
	return nil
}

func (o *replOptions) connect(dir string, settings *config.Settings) (doorSession, error) {
	path, err := resolveServerSocket(o.server, func() (*config.Settings, error) { return settings, nil })
	if err != nil {
		return doorSession{}, err
	}
	in, out, wait, err := dialServerSocket(context.Background(), path)
	if err != nil {
		return doorSession{}, err
	}
	// Checked after Dial so auto_attach still falls back cleanly to standalone
	// (where process flags are valid) when no server is running.
	if o.processFlag != "" {
		_ = wait()
		return doorSession{}, fmt.Errorf("--%s %w", o.processFlag, errProcessFlag)
	}
	profile := o.profile
	if profile == "" && !o.cont && o.resume == "" {
		profile = interactiveProfileKey(settings, o.door)
	}
	// Hand off the verified connection rather than racing a second dial.
	s := doorSession{attached: true, workingDir: dir, verifyResumeDir: o.workingDir != "", profile: profile, model: o.model, cont: o.cont, resumeID: o.resume, copyScreen: settings.UICopy == "screen",
		startServer: func([]string) (io.WriteCloser, io.ReadCloser, func() error, error) { return in, out, wait, nil },
	}
	if o.server != "" || os.Getenv(client.EnvServer) != "" || settings.Server.Socket != "" {
		s.reconnectServer = path
	}
	if o.ephemeral {
		s.mode = "ephemeral"
	}
	return s, nil
}

// errContinueResume is the refusal both doors share: each checks it
// before its settings resolve, so a line that names both flags is
// refused for the flags, whatever shape its settings are in.
var (
	errContinueResume  = errors.New("--continue and --resume are alternatives: give one")
	errEphemeralResume = errors.New("--continue and --resume open a logged session, and this command runs without one: drop --ephemeral, or the settings' session.mode")
)

// serverArgs returns the argv the repl hands its server: the serve
// subcommand, the flags the line parsed spelled a second time for the
// child, and the profile word the settings name.
func (o *replOptions) serverArgs(inv clicontract.Invocation, settings *config.Settings) []string {
	args := append([]string{repl.ServeSubcommand}, renderFlags(inv, serverFlagSpecs())...)
	return append(args, o.profileArg(inv, settings)...)
}

// profileArg returns the --profile words the repl spells for the serve
// child, and nothing when there are none.
//
// The settings name the profile the door runs under, distinct from the
// sessions a consumer drives: the settings' own profile is the spawned
// children's default, and the conversation the operator opens is not
// that. The door's own key (repl_profile or tui_profile) wins, and
// interactive_profile covers both doors; an empty key counts as absent. The flag wins over the setting the way it wins everywhere
// else, so the word is spelled only when the command named none and
// the setting holds one — an absent key leaves the child to resolve
// the settings' profile, the way it did before this key existed.
//
// A reopened session is not that conversation either: it runs under
// the profile its log records, so the word is spelled only for a
// session the repl starts, and spelling it for a reopen would make
// the child build a runtime the reopened session never runs.
func (o *replOptions) profileArg(inv clicontract.Invocation, settings *config.Settings) []string {
	if inv.Supplied["profile"] {
		return nil
	}
	if o.cont || o.resume != "" {
		return nil
	}
	if name := interactiveProfileKey(settings, o.door); name != "" {
		return []string{"--profile=" + name}
	}
	return nil
}

// interactiveProfileKey returns the interactive profile key a door names:
// its own key, then the shared interactive_profile. An empty key counts
// as absent.
func interactiveProfileKey(settings *config.Settings, d door) string {
	own := settings.ReplProfile
	if d == doorTUI {
		own = settings.TUIProfile
	}
	for _, name := range []*string{own, settings.InteractiveProfile} {
		if name != nil && *name != "" {
			return *name
		}
	}
	return ""
}

// doorProfileName is the profile a new conversation opens under in a
// door. It is the profile resolution the session build reads, with the
// door's interactive key spelled as the override the way profileArg
// spells it for the child, so a session the default listing filters on
// is a session the door would have opened.
func doorProfileName(settings *config.Settings, d door) string {
	// The standard composition is the one this binary links, so its
	// profile names are the ones a build would resolve.
	standardProfiles := standard.LinkedProfiles()
	opts := config.BuildOptions{
		Settings:       settings,
		Overrides:      config.Overrides{Profile: interactiveProfileKey(settings, d)},
		DefaultProfile: standard.DefaultProfile(),
		Profiles:       standardProfiles,
	}
	// The name comes back beside the error: the interactive key or the
	// settings' profile naming a profile this binary does not link fails
	// the build the same way, so the filter answers with the name the
	// resolution picked and the door's own refusal says why it is not
	// buildable.
	name, _ := config.ResolveProfileName(opts)
	return name
}

// storeError marks a failure of the session store itself: the
// directory the settings point at exists, but opening or reading it
// failed. The line the repl parsed is not at fault, so the exit is
// operational rather than a refusal.
type storeError struct{ err error }

func (e *storeError) Error() string { return e.err.Error() }

func (e *storeError) Unwrap() error { return e.err }

// resumeID returns the session the repl opens: the id --resume names, or
// the one --continue picks out of the store.
//
// No flag is the empty id, which opens a new session. So is --continue
// with nothing to continue: the caller refuses that case, rather than
// start a session nobody asked for.
//
// Either flag opens a session already on disk, so the session it opens is
// one the store holds: an id it does not hold, or a session that works in
// another directory, is refused here, before a server starts.
//
// --resume reads the session's own log, so a sibling that will not open is
// not this session's failure. --continue reads the store's listing: which
// session is the newest is only in the store's answer.
func (o *replOptions) resumeID(workingDir string, settings *config.Settings) (string, error) {
	if o.cont && o.resume != "" {
		return "", errContinueResume
	}
	if !o.cont && o.resume == "" {
		return "", nil
	}
	overrides, err := o.overrides()
	if err != nil {
		return "", err
	}
	if config.SessionMode(settings, overrides) == "ephemeral" {
		return "", errEphemeralResume
	}
	dir, err := config.SessionDirectory(settings, overrides)
	if err != nil {
		return "", err
	}
	if o.resume != "" {
		return namedSession(dir, o.resume, workingDir)
	}
	// The store's own failure is operational, not a refusal: the
	// directory the settings point at is not the line's fault, and the
	// same failure is operational on the sessions commands.
	store, err := session.NewStore(dir)
	if err != nil {
		return "", &storeError{err}
	}
	defer store.Close()
	listings, err := store.List(context.Background())
	if err != nil {
		return "", &storeError{err}
	}
	listing, ok := pickContinue(listings, workingDir)
	if !ok {
		return "", nil
	}
	return listing.ID, nil
}

// namedSession returns the session --resume names, once the store holds it
// and it works where this repl does.
//
// The session's own log is what it reads, not the store's listing: the
// listing reads every session in the directory, and one of them being
// unreadable is not this session's failure.
//
// The session's tools run in the directory it recorded, while the
// statusline, the settings' rules and the decider read the one the repl
// runs in, so a session from another directory is refused rather than run
// half in each. storeDir is where the id was looked for, which is what a
// person needs to hear when it is not there.
//
// A session another process holds is not refused here: the load reports
// the lock, and a refusal there says the same thing with the session's
// own answer.
func namedSession(storeDir, id, workingDir string) (string, error) {
	meta, err := session.MetadataOf(storeDir, id)
	switch {
	case errors.Is(err, session.ErrSessionNotFound):
		return "", fmt.Errorf("no session %s in %s", id, storeDir)
	case errors.Is(err, session.ErrInvalidSessionID):
		return "", fmt.Errorf("%s is not a session id: an id is a plain name", id)
	case err != nil:
		return "", err
	}
	if !sameDir(meta.WorkingDir, workingDir) {
		return "", fmt.Errorf("session %s works in %s: resume it from there, or pass --working-dir %s",
			id, meta.WorkingDir, meta.WorkingDir)
	}
	return id, nil
}

// pickContinue returns the session --continue opens: the one whose last
// activity is latest among the sessions that work in dir and that no
// process holds.
func pickContinue(listings []session.Listing, dir string) (session.Listing, bool) {
	candidates := make([]commands.ContinueCandidate, len(listings))
	for i, listing := range listings {
		candidates[i] = commands.ContinueCandidate{
			ID:          listing.ID,
			WorkingDir:  listing.WorkingDir,
			Activity:    listing.LastActivity,
			Unavailable: listing.Locked,
			Closed:      listing.Closed(),
		}
	}
	id, ok := commands.PickContinue(candidates, dir)
	if !ok {
		return session.Listing{}, false
	}
	for _, listing := range listings {
		if listing.ID == id {
			return listing, true
		}
	}
	return session.Listing{}, false
}

// sameDir reports whether two paths name the same directory.
func sameDir(a, b string) bool {
	return commands.SameDir(a, b)
}

// canonicalDir resolves one side of a directory comparison.
func canonicalDir(path string) string {
	return commands.CanonicalDir(path)
}

// historyPath is where the repl keeps its input history between
// sessions. A cache directory the system does not name means no
// history, not a failure.
func historyPath() string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	history := filepath.Join(cache, "poo", "repl-history-v2")
	// readline's history save does not create directories: the parent
	// is here, once, or the save fails quietly every session.
	if err := os.MkdirAll(filepath.Dir(history), 0o755); err != nil {
		return ""
	}
	return history
}
