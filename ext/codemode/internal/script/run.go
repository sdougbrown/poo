// Package script holds the run limits and output accounting shared by engines.
package script

import (
	"context"
	"fmt"
	"math"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/codemode"
	"github.com/sdougbrown/poo/internal/caps"
)

const (
	DefaultTimeoutS       = 120
	DefaultScriptMaxBytes = 64 * 1024
	DefaultMaxScriptDepth = 8
	DefaultMaxScriptCalls = 64
	DefaultOutputCapChars = 16 * 1024
	MaxGatherWidth        = 16
)

// CheckRun validates the limits, script size and tool bridge, and fills shared defaults.
func CheckRun(opts codemode.RunOptions) (codemode.Limits, error) {
	l := opts.Limits
	for _, limit := range []struct {
		name  string
		value int
	}{
		{"timeout_s", l.TimeoutS},
		{"script_max_bytes", l.ScriptMaxBytes},
		{"max_script_depth", l.MaxScriptDepth},
		{"max_script_calls", l.MaxScriptCalls},
		{"output_cap_chars", l.OutputCapChars},
		{"exec_steps", l.ExecSteps},
	} {
		if limit.value < 0 {
			return codemode.Limits{}, fmt.Errorf("the codemode limit %s is negative", limit.name)
		}
	}
	const maxTimeoutS = math.MaxInt64 / int64(time.Second)
	if int64(l.TimeoutS) > maxTimeoutS {
		return codemode.Limits{}, fmt.Errorf("the codemode limit timeout_s is over the %d second maximum", maxTimeoutS)
	}
	if l.TimeoutS == 0 {
		l.TimeoutS = DefaultTimeoutS
	}
	if l.ScriptMaxBytes == 0 {
		l.ScriptMaxBytes = DefaultScriptMaxBytes
	}
	if l.OutputCapChars == 0 {
		l.OutputCapChars = DefaultOutputCapChars
	}
	if l.MaxScriptDepth == 0 {
		l.MaxScriptDepth = DefaultMaxScriptDepth
	}
	if l.MaxScriptCalls == 0 {
		l.MaxScriptCalls = DefaultMaxScriptCalls
	}
	if len(opts.Script) > l.ScriptMaxBytes {
		return codemode.Limits{}, fmt.Errorf("the script is %d bytes, over the %d byte limit", len(opts.Script), l.ScriptMaxBytes)
	}
	if opts.Nested == nil {
		return codemode.Limits{}, fmt.Errorf("the script has no way to call tools")
	}
	return l, nil
}

// Scripts accounts for nested invocations on the interpreter goroutine.
// Depth belongs to each invocation, not to this run-wide counter.
type Scripts struct {
	Resolver core.ScriptResolver
	Limits   codemode.Limits
	Deps     []core.ScriptRef
	calls    int
	seen     map[core.ScriptRef]bool
}

func (s *Scripts) Resolve(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.Resolver == nil {
		return "", fmt.Errorf("saved scripts are not available in this run")
	}
	if s.calls >= s.Limits.MaxScriptCalls {
		return "", fmt.Errorf("saved script calls exceed tools.codemode.max_script_calls (%d)", s.Limits.MaxScriptCalls)
	}
	s.calls++
	def, err := s.Resolver.ResolveScript(core.ScriptEngineCodemode, name)
	if err != nil {
		return "", err
	}
	if len(def.Source) > s.Limits.ScriptMaxBytes {
		return "", fmt.Errorf("saved script %q is %d bytes, over tools.codemode.script_max_bytes (%d)", name, len(def.Source), s.Limits.ScriptMaxBytes)
	}
	ref := core.ScriptRef{Name: def.Name, Engine: def.Engine, Revision: def.Revision, Sha256: def.Sha256}
	if s.seen == nil {
		s.seen = make(map[core.ScriptRef]bool)
	}
	if !s.seen[ref] {
		s.seen[ref] = true
		s.Deps = append(s.Deps, ref)
	}
	return def.Source, nil
}

type Output struct {
	Lines     []string
	Truncated bool
	printed   int
}

func (o *Output) Print(msg string, limit int) {
	room := limit - o.printed
	if room <= 0 {
		o.Truncated = true
		return
	}
	n := utf8.RuneCountInString(msg)
	if n > room {
		msg = caps.RunePrefix(msg, room) + " …"
		n = room + 2
		o.Truncated = true
	}
	o.Lines = append(o.Lines, msg)
	o.printed += n + 1
}
