package repl

import (
	"os/exec"
	"strings"
	"sync"

	"github.com/sdougbrown/poo/client"
)

// status is what the statusline says. The repl fills it in as it
// learns: the session names the model, the runs report the token
// accounting, and the working directory names the folder and the
// branch.
type status struct {
	// mu guards the fields: the mutations and the render run on two
	// goroutines — the session's loop and the editor's keys — and a
	// render that tore a concurrent write would paint a row no one
	// asked for.
	mu sync.Mutex
	// dir is the directory the session's tools work in.
	dir string
	// branch is the git branch of dir, when dir is a repository.
	branch string
	// model is the name the session's chat model answers to.
	model string
	// level is the reasoning level the session runs at. It is empty when
	// the session sends no reasoning setting.
	level string
	// promptLimit is the largest prompt the model takes, in tokens: the
	// smaller of its window and its endpoint's input cap. Zero says the
	// repl does not know it.
	promptLimit int
	// inputTokens is the last request's prompt-token count, the
	// closest thing on the wire to the context's size.
	inputTokens int
}

// gitBranch returns the branch of the repository at dir.
//
// A directory that is not a repository, or a git the repl cannot run,
// has no branch: the statusline leaves the segment out.
func gitBranch(dir string) (string, bool) {
	out, err := exec.Command("git", "-C", dir, "symbolic-ref", "--short", "HEAD").Output()
	if err == nil {
		if branch := strings.TrimSpace(string(out)); branch != "" {
			return branch, true
		}
	}
	// A detached head has no symbolic ref; the commit names it.
	out, err = exec.Command("git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	if err == nil {
		if branch := strings.TrimSpace(string(out)); branch != "" {
			return branch, true
		}
	}
	return "", false
}

// newStatus reads the parts of the statusline a session does not name.
func newStatus(dir string) *status {
	s := &status{dir: dir}
	if dir != "" {
		if branch, ok := gitBranch(dir); ok {
			s.branch = branch
		}
	}
	return s
}

// mutate applies fn to the fields under the status's lock. The
// status's changes funnel through it, so a change and its read cannot
// tear each other.
func (s *status) mutate(fn func(*status)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// chatModel returns the name the session's chat model answers to.
func (s *status) chatModel() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

// reasoning returns the level the session runs at.
func (s *status) reasoning() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.level
}

// line renders the statusline: the folder, the branch, the model and
// the context's fill, dimmed to stay behind the conversation. The repl
// sends it to the footer's bottom row, below the editor's own rows.
// The render takes the lock the mutations hold, so it never tears a
// concurrent write.
func (s *status) line() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var segments []string
	if s.dir != "" {
		segments = append(segments, "⌂ "+folderName(s.dir))
	}
	if s.branch != "" {
		segments = append(segments, "⎇ "+s.branch)
	}
	if s.model != "" {
		segments = append(segments, ansiCyan+s.model+ansiReset)
	}
	if s.level != "" {
		segments = append(segments, "🧠 "+s.level)
	}
	if s.inputTokens > 0 {
		ctx := client.Tokens(s.inputTokens)
		if s.promptLimit > 0 {
			ctx += "/" + client.Tokens(s.promptLimit)
		}
		segments = append(segments, "ctx "+ctx)
	}
	if len(segments) == 0 {
		return ""
	}
	return ansiDim + strings.Join(segments, " │ ") + ansiReset
}

// folderName returns the directory a statusline names: the folder's
// own name, or the whole path for the filesystem's root.
func folderName(dir string) string {
	dir = strings.TrimRight(dir, "/")
	if dir == "" {
		return "/"
	}
	if i := strings.LastIndexByte(dir, '/'); i >= 0 {
		return dir[i+1:]
	}
	return dir
}

// setTokens records what the last request cost.
func (s *status) setTokens(inputTokens int) {
	if inputTokens >= 0 {
		s.inputTokens = inputTokens
	}
}

// setPromptLimit records the largest prompt the model the session runs
// takes. A limit of zero says the catalog does not know it, and the line
// drops it rather than keeping the last model's.
func (s *status) setPromptLimit(promptLimit int) {
	s.promptLimit = promptLimit
}
