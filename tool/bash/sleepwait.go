package bash

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/sdougbrown/poo"
	"mvdan.cc/sh/v3/syntax"
)

// SleepWaitThreshold is the minimum leading sleep duration refused while
// one or more of the run's background jobs are running.
const SleepWaitThreshold = 15 * time.Second

// checkSleepWait refuses commands that start with a long sleep while
// background jobs are running, so the model ends its turn instead of
// burning wall-clock time polling a managed job.
func checkSleepWait(command string, runningJobs []string) error {
	if len(runningJobs) == 0 {
		return nil
	}
	dur, ok := leadingSleepDuration(command)
	if !ok || dur < SleepWaitThreshold {
		return nil
	}
	shown := dur.Round(100 * time.Millisecond)
	if len(runningJobs) == 1 {
		return poo.InvalidArgsf(
			"bash: refused leading sleep (%s) while background job %s is running; do not sleep or poll for it. Continue independent work, or end your turn with no tool calls and the job's result will arrive automatically and start your next turn",
			shown, runningJobs[0],
		)
	}
	return poo.InvalidArgsf(
		"bash: refused leading sleep (%s) while background jobs %s are running; do not sleep or poll for them. Continue independent work, or end your turn with no tool calls and each job's result will arrive automatically and start your next turn",
		shown, strings.Join(runningJobs, ", "),
	)
}

// leadingSleepDuration reports the sleep duration when the command's first
// executed statement is a bare numeric sleep call.
func leadingSleepDuration(command string) (time.Duration, bool) {
	if !strings.Contains(command, "sleep") {
		return 0, false
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) == 0 {
		return 0, false
	}
	return stmtLeadingSleep(file.Stmts[0])
}

func stmtLeadingSleep(stmt *syntax.Stmt) (time.Duration, bool) {
	if stmt == nil || stmt.Cmd == nil {
		return 0, false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		return callSleepDuration(cmd)
	case *syntax.BinaryCmd:
		if cmd.Op == syntax.AndStmt || cmd.Op == syntax.OrStmt {
			return stmtLeadingSleep(cmd.X)
		}
	}
	return 0, false
}

func callSleepDuration(call *syntax.CallExpr) (time.Duration, bool) {
	if len(call.Args) < 2 {
		return 0, false
	}
	name, ok := literalWord(call.Args[0])
	if !ok || (name != "sleep" && name != "/bin/sleep" && name != "/usr/bin/sleep") {
		return 0, false
	}
	var totalSeconds float64
	for _, arg := range call.Args[1:] {
		text, ok := literalWord(arg)
		if !ok {
			return 0, false
		}
		sec, ok := parseSleepArg(text)
		if !ok {
			return 0, false
		}
		totalSeconds += sec
	}
	const maxSeconds = float64(math.MaxInt64) / float64(time.Second)
	if totalSeconds >= maxSeconds {
		return time.Duration(math.MaxInt64), true
	}
	return time.Duration(totalSeconds * float64(time.Second)), true
}

func literalWord(w *syntax.Word) (string, bool) {
	if w == nil || len(w.Parts) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, dp := range p.Parts {
				lit, ok := dp.(*syntax.Lit)
				if !ok {
					return "", false
				}
				b.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

func parseSleepArg(s string) (float64, bool) {
	if s == "" || strings.Contains(s, "_") {
		return 0, false
	}
	mult := 1.0
	num := s
	switch s[len(s)-1] {
	case 's':
		num = s[:len(s)-1]
	case 'm':
		mult = 60
		num = s[:len(s)-1]
	case 'h':
		mult = 3600
		num = s[:len(s)-1]
	case 'd':
		mult = 86400
		num = s[:len(s)-1]
	}
	if num == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(num, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v * mult, true
}
