// Package commands shares the slash-command vocabulary and session actions of both terminal interfaces.
package commands

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

type Door uint8

const (
	REPL Door = 1 << iota
	TUI
	both = REPL | TUI
)

type Name string

const (
	Quit     Name = "/quit"
	Detach   Name = "/detach"
	Kill     Name = "/kill"
	HelpList Name = "/help"
	Less     Name = "/less"
	Model    Name = "/model"
	Models   Name = "/models"
	Roles    Name = "/roles"
	Cancel   Name = "/cancel"
	Thinking Name = "/thinking"
	BG       Name = "/bg"
	Attach   Name = "/attach"
	CD       Name = "/cd"
	Copy     Name = "/copy"
	Compact  Name = "/compact"
)

type Command struct {
	Name Name
	// Help is the command's line in /help and in the TUI's completion.
	Help    string
	arg     string
	doors   Door
	aliases []string
}

var table = []Command{
	{Name: Quit, Help: "leave the session", doors: both, aliases: []string{"/q", "/exit"}},
	{Name: Detach, Help: "leave the session running on the server", doors: both},
	{Name: Kill, Help: "close the session and stop its jobs and feeds", doors: both},
	{Name: Less, Help: "read the transcript again in less", doors: REPL},
	{Name: Model, arg: "model", Help: "list or switch chat models", doors: both},
	{Name: Models, arg: "model", Help: "re-probe endpoints, then list or switch chat models", doors: both},
	{Name: Roles, arg: "role model", Help: "list the session's roles, or move one to a model", doors: REPL},
	{Name: Thinking, arg: "level", Help: "cycle or set the reasoning level (Shift+Tab cycles)", doors: both},
	{Name: Cancel, Help: "stop the running turn (Esc)", doors: both},
	{Name: BG, Help: "move the running call to a job", doors: both},
	{Name: Attach, arg: "note", Help: "upload files through tssh", doors: TUI},
	{Name: CD, arg: "dir", Help: "show or set the directory the session is working in", doors: both},
	{Name: Copy, Help: "copy the last reply's markdown to the clipboard", doors: both},
	{Name: Compact, arg: "focus", Help: "compact the session's context", doors: both},
	{Name: HelpList, Help: "show this list", doors: both, aliases: []string{"/h", "?"}},
}

func (c Command) Available(door Door) bool { return c.doors&door != 0 }

// Usage is how the command is typed: its name, and its argument in brackets
// when it takes one.
func (c Command) Usage() string {
	if c.arg == "" {
		return string(c.Name)
	}
	return string(c.Name) + " [" + c.arg + "]"
}

// Extra is a command a client adds to the table: a plugin-declared slash
// command, offered beside the built-in vocabulary.
type Extra struct {
	// Name is the command as it is typed, e.g. "/rename".
	Name Name
	// Arg is the command's argument in brackets, empty when it takes none.
	Arg string
	// Help is the command's line in /help and in completion.
	Help string
}

// command reads the extra as a table entry. An extra is the TUI's: the
// plugins that declare one decorate the view the TUI draws.
func (e Extra) command() Command {
	return Command{Name: e.Name, arg: e.Arg, Help: e.Help, doors: TUI}
}

// Reserved returns every name and alias the table answers to, across both
// doors: the names a client-added command may not take.
func Reserved() []string {
	var out []string
	for _, entry := range table {
		out = append(out, string(entry.Name))
		out = append(out, entry.aliases...)
	}
	return out
}

// Offered returns the commands a door runs, in the table's order.
func Offered(door Door) []Command { return OfferedExtra(door, nil) }

// OfferedExtra is Offered with the extras a client adds, after the table's
// own commands.
func OfferedExtra(door Door, extras []Extra) []Command {
	var out []Command
	for _, entry := range table {
		if entry.Available(door) {
			out = append(out, entry)
		}
	}
	for _, extra := range extras {
		if entry := extra.command(); entry.Available(door) {
			out = append(out, entry)
		}
	}
	return out
}

// Resolve recognizes a bare command or a command followed by a space and an
// argument. A line that is not a command returns the zero value.
func Resolve(line string) (Command, string) { return ResolveExtra(line, nil) }

// ResolveExtra is Resolve with the extras a client adds. The table's own
// commands are read first: an extra never shadows one.
func ResolveExtra(line string, extras []Extra) (Command, string) {
	name, arg, hasArg := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	for _, entry := range table {
		if name == string(entry.Name) || slices.Contains(entry.aliases, name) {
			if !hasArg || entry.arg != "" {
				return entry, arg
			}
			return Command{}, ""
		}
	}
	for _, extra := range extras {
		if name != string(extra.Name) {
			continue
		}
		if !hasArg || extra.Arg != "" {
			return extra.command(), arg
		}
		return Command{}, ""
	}
	return Command{}, ""
}

// Help is the /help text for a door.
func Help(door Door) string { return HelpExtra(door, nil) }

// HelpExtra is Help with the extras a client adds, after the table's own
// commands.
func HelpExtra(door Door, extras []Extra) string {
	var lines []string
	for _, entry := range table {
		help := entry.Help
		if !entry.Available(door) {
			switch entry.doors {
			case REPL:
				help += " (REPL only)"
			case TUI:
				help += " (TUI only)"
			}
		}
		lines = append(lines, fmt.Sprintf("%-18s%s", entry.Usage(), help))
	}
	for _, extra := range extras {
		entry := extra.command()
		help := entry.Help
		if !entry.Available(door) {
			help += " (TUI only)"
		}
		lines = append(lines, fmt.Sprintf("%-18s%s", entry.Usage(), help))
	}
	return strings.Join(lines, "\n")
}

var (
	ErrUnsupported         = errors.New("server does not support shared attachments")
	ErrNoSessionToContinue = errors.New("no session to continue")
	ErrWrongWorkingDir     = errors.New("session works in a different directory")
	ErrSessionNotFound     = errors.New("session not found")
)

// StartExitCode maps a session startup failure to a CLI exit code: usage-class
// refusals like --continue finding no session, --resume naming a missing or
// invalid session, or --resume directory mismatch return 2, matching standalone.
func StartExitCode(err error) int {
	if errors.Is(err, ErrNoSessionToContinue) || errors.Is(err, ErrWrongWorkingDir) || errors.Is(err, ErrSessionNotFound) {
		return 2
	}
	return 1
}

const (
	NotAttached = "not attached to a shared server; use /quit to exit"
	Choices     = "detach (d) / kill (k) / cancel (c)"
)

// ParseExitChoice interprets a reply or key name at the busy-exit prompt
// (Choices). It returns (Detach, true) or (Kill, true) for those actions,
// ("", true) for cancel, and ("", false) when input is unrecognized.
func ParseExitChoice(input string) (Name, bool) {
	switch strings.ToLower(strings.TrimSpace(input)) {
	case "d", "detach":
		return Detach, true
	case "k", "kill":
		return Kill, true
	case "c", "cancel", "esc", "":
		return "", true
	default:
		return "", false
	}
}

type Session struct {
	WorkingDir, Profile, Model, Mode string
	ResumeID                         string
	Continue                         bool
	VerifyResumeDir                  bool
}

func Open(conn *client.Conn, opts Session) (protocol.SessionInfo, error) {
	var info protocol.SessionInfo
	if opts.Continue {
		id, err := latest(conn, opts.WorkingDir)
		if err != nil {
			return info, err
		}
		opts.ResumeID = id
	}
	if opts.ResumeID != "" {
		if !opts.Continue && opts.VerifyResumeDir && opts.WorkingDir != "" {
			if err := verifyResumeDir(conn, opts.ResumeID, opts.WorkingDir); err != nil {
				return info, err
			}
		}
		// Loading an ID already in the hub joins the live session, even when ephemeral.
		err := conn.Call(protocol.MethodSessionLoad, protocol.LoadParams{SessionID: opts.ResumeID}, &info)
		var refusal *protocol.Error
		if errors.As(err, &refusal) && refusal.Data != nil {
			switch refusal.Data.Code {
			case protocol.DataSessionNotFound, protocol.DataInvalidParams:
				return info, fmt.Errorf("%w: %w", ErrSessionNotFound, err)
			}
		}
		return info, err
	}
	params := protocol.CreateParams{WorkingDir: opts.WorkingDir, Profile: opts.Profile, Mode: opts.Mode}
	if opts.Model != "" {
		params.Models = &protocol.ModelRoles{Chat: opts.Model}
	}
	err := conn.Call(protocol.MethodSessionCreate, params, &info)
	return info, err
}

func verifyResumeDir(conn *client.Conn, id, dir string) error {
	rows, err := ListSessions(conn, protocol.ListParams{Limit: protocol.MaxSessionListLimit})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.SessionID == id {
			if row.WorkingDir != "" && !SameDir(row.WorkingDir, dir) {
				return fmt.Errorf("%w: session %s works in %s: resume it from there, or pass --working-dir %s",
					ErrWrongWorkingDir, id, row.WorkingDir, row.WorkingDir)
			}
			return nil
		}
	}
	return nil
}

// ContinueCandidate is one session considered by --continue.
type ContinueCandidate struct {
	ID          string
	WorkingDir  string
	Activity    time.Time
	Unavailable bool
	// Closed marks a tombstoned session: --continue skips it, and it is
	// not called unavailable.
	Closed bool
}

// CanonicalDir resolves a directory path for equality comparisons.
func CanonicalDir(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs
	}
	return resolved
}

// SameDir reports whether two paths name the same directory.
func SameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return CanonicalDir(a) == CanonicalDir(b)
}

// PickContinue returns the ID of the most recently active available
// session whose WorkingDir matches dir.
func PickContinue(candidates []ContinueCandidate, dir string) (string, bool) {
	target := CanonicalDir(dir)
	if target == "" {
		return "", false
	}
	var best ContinueCandidate
	for _, c := range candidates {
		if c.Unavailable || c.Closed || c.WorkingDir == "" || CanonicalDir(c.WorkingDir) != target {
			continue
		}
		if best.ID == "" || c.Activity.After(best.Activity) {
			best = c
		}
	}
	return best.ID, best.ID != ""
}

// ListSessions fetches every page of session/list matching query, guarding
// against empty non-final pages and non-advancing cursors.
func ListSessions(conn *client.Conn, query protocol.ListParams) ([]protocol.SessionRow, error) {
	if query.Limit <= 0 {
		query.Limit = protocol.MaxSessionListLimit
	}
	rows := []protocol.SessionRow{}
	for {
		var page protocol.ListResult
		if err := conn.Call(protocol.MethodSessionList, query, &page); err != nil {
			return nil, err
		}
		rows = append(rows, page.Sessions...)
		if !page.HasMore {
			return rows, nil
		}
		if len(page.Sessions) == 0 {
			return nil, errors.New("empty session/list page with more sessions")
		}
		next := page.Sessions[len(page.Sessions)-1].SessionID
		if next == "" || query.Before != "" && next >= query.Before {
			return nil, errors.New("invalid session/list cursor")
		}
		query.Before = next
	}
}

// Pages are ordered by ID, not by last activity. Only this hub's live
// sessions can be joined while open.
func latest(conn *client.Conn, dir string) (string, error) {
	rows, err := ListSessions(conn, protocol.ListParams{Limit: protocol.MaxSessionListLimit})
	if err != nil {
		return "", err
	}
	candidates := make([]ContinueCandidate, len(rows))
	for i, row := range rows {
		at, err := time.Parse(time.RFC3339Nano, row.LastActivity)
		if err != nil {
			at, _ = time.Parse(time.RFC3339Nano, row.CreatedAt)
		}
		candidates[i] = ContinueCandidate{
			ID:          row.SessionID,
			WorkingDir:  row.WorkingDir,
			Activity:    at,
			Unavailable: row.Open && !row.Live,
		}
	}
	id, ok := PickContinue(candidates, dir)
	if !ok {
		return "", fmt.Errorf("%w in %s", ErrNoSessionToContinue, dir)
	}
	return id, nil
}

// Exit returns a nonempty prompt only when the server refused the
// conditional close. Never retry an ambiguous failure as a kill.
func Exit(conn *client.Conn, id string, action Name) (string, error) {
	switch action {
	case Detach:
		return "", conn.Call(protocol.MethodSessionDetach, protocol.DetachParams{SessionID: id}, nil)
	case Kill, Quit:
		params := protocol.CloseParams{SessionID: id, IfIdle: action == Quit}
		err := conn.Call(protocol.MethodSessionClose, params, nil)
		var refusal *protocol.Error
		if params.IfIdle && errors.As(err, &refusal) && refusal.Data != nil && refusal.Data.Code == protocol.DataSessionBusy {
			d := refusal.Data
			if d.Attachments == nil || d.Running == nil || d.ActiveJobs == nil || d.ActiveFeeds == nil {
				return "session busy", nil
			}
			return fmt.Sprintf("attachments=%d running=%t jobs=%d feeds=%d", *d.Attachments, *d.Running, *d.ActiveJobs, *d.ActiveFeeds), nil
		}
		return "", err
	default:
		return "", fmt.Errorf("unknown exit action %q", action)
	}
}

// FormatCompactResult renders a session/compact answer for terminal UIs.
func FormatCompactResult(res protocol.CompactResult) string {
	if !res.Compacted {
		if res.Reason != "" {
			return "nothing to compact: " + res.Reason
		}
		return "nothing to compact"
	}
	strategy := res.Strategy
	if strategy == "" {
		strategy = "compaction"
	}
	switch res.Form {
	case "end":
		if strategy == "handoff" {
			return fmt.Sprintf("wrote handoff (%d tokens)", res.BeforeTokens)
		}
		return fmt.Sprintf("wrote %s handoff (%d tokens)", strategy, res.BeforeTokens)
	case "window":
		return fmt.Sprintf("compacted window with %s (%d → %d tokens)", strategy, res.BeforeTokens, res.AfterTokens)
	default:
		if res.ReplacedTurns == 1 {
			return fmt.Sprintf("compacted 1 turn with %s (%d → %d tokens)", strategy, res.BeforeTokens, res.AfterTokens)
		}
		if res.ReplacedTurns > 1 {
			return fmt.Sprintf("compacted %d turns with %s (%d → %d tokens)", res.ReplacedTurns, strategy, res.BeforeTokens, res.AfterTokens)
		}
		return fmt.Sprintf("compacted with %s (%d → %d tokens)", strategy, res.BeforeTokens, res.AfterTokens)
	}
}

// ExitAlreadyEnded reports whether an exit RPC failed because the session or
// attachment is already gone, so the interface should close rather than trap
// the user.
func ExitAlreadyEnded(err error) bool {
	var refusal *protocol.Error
	if errors.As(err, &refusal) && refusal.Data != nil {
		switch refusal.Data.Code {
		case protocol.DataSessionNotFound, protocol.DataSessionClosed, protocol.DataNotAttached:
			return true
		}
	}
	return false
}
