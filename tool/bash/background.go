package bash

import (
	"encoding/json"
	"strings"

	"github.com/sdougbrown/poo"
	"mvdan.cc/sh/v3/syntax"
)

// EndsInBackground reports whether the command's last statement runs in
// the background.
func EndsInBackground(command string) bool {
	if !strings.Contains(command, "&") {
		return false
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) == 0 {
		return false
	}
	return file.Stmts[len(file.Stmts)-1].Background
}

// BackgroundShorthand translates a single asynchronous list into a job request.
func (t *Tool) BackgroundShorthand(raw json.RawMessage) (json.RawMessage, error) {
	var args map[string]json.RawMessage
	var command string
	if json.Unmarshal(raw, &args) != nil || json.Unmarshal(args["command"], &command) != nil {
		return nil, nil
	}
	if !strings.Contains(command, "&") {
		return nil, nil
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) == 0 {
		// Bash still owns syntax errors and syntax the parser does not understand.
		return nil, nil
	}
	stmt := file.Stmts[len(file.Stmts)-1]
	if !stmt.Background {
		return nil, nil
	}
	if len(file.Stmts) != 1 {
		return nil, refusal(jobAdvice)
	}
	if problem := listProblem(stmt); problem != "" {
		return nil, refusal(problem)
	}
	operator := int(stmt.Semicolon.Offset())
	withoutOperator := *stmt
	withoutOperator.Semicolon = syntax.Pos{}
	end := int(withoutOperator.End().Offset())
	if strings.Trim(command[end:operator], " \t") != "" {
		end = operator
	}
	trail := command[operator+1:]
	if strings.TrimSpace(trail) == "" {
		trail = ""
	} else if strings.HasPrefix(trail, "#") {
		// The operator itself can delimit a comment.
		trail = " " + trail
	}
	effective := command[:end] + trail
	args["command"], _ = json.Marshal(effective)
	return json.Marshal(args)
}

// The guidance a refusal carries. A refusal that names the wrong escape
// hatch is worse than one that names none: the model follows it, and
// the advice fails.
const (
	// jobAdvice points at the job the model asked for with the call
	// it could not translate.
	jobAdvice = `bash: cannot turn this trailing & into a job; put the work in a separate call with "background": true and omit the trailing &`
	// detachAdvice points at the one spelling that outlives a
	// foreground call. A job tears its command down like a foreground
	// call does, so pointing a detached command at one would kill it.
	detachAdvice = `bash: cannot turn this trailing & into a job; a detached session is the one shape that outlives a foreground call, so drop the "&" and detach it with setsid`
)

// refusal is the argument error a list the shell cannot hand to a job
// gets.
func refusal(advice string) error { return poo.InvalidArgsf("%s", advice) }

// setsid leaves the process group, so the teardown that ends every
// other call cannot reach it. nohup and disown do not: nohup only
// ignores SIGHUP and disown only edits the shell's job table, so a job
// that ends with SIGTERM kills them like any other command.
const detaches = "setsid"

// listProblem reports why the list behind a trailing & cannot become a
// job, as the guidance its refusal should carry. An empty result means
// it can.
func listProblem(stmt *syntax.Stmt) string {
	problem := ""
	syntax.Walk(stmt, func(node syntax.Node) bool {
		if problem != "" {
			return false
		}
		switch n := node.(type) {
		case *syntax.Stmt:
			// Only the list's own & backgrounds it: a nested one leaves
			// work the job's teardown would have to reach.
			if n.Background && n != stmt {
				problem = jobAdvice
			}
		case *syntax.CallExpr:
			if len(n.Args) == 0 {
				problem = jobAdvice
				break
			}
			switch n.Args[0].Lit() {
			case detaches:
				problem = detachAdvice
			case "nohup", "disown":
				problem = jobAdvice
			}
		case *syntax.BinaryCmd:
			// A pipe or a && list runs as one job.
		case *syntax.TimeClause:
			// time changes how the list is reported, not what it runs.
		case syntax.Command, *syntax.CmdSubst, *syntax.ProcSubst:
			problem = jobAdvice
		case *syntax.Redirect:
			if n.Hdoc != nil {
				problem = jobAdvice
			}
		}
		return problem == ""
	})
	if problem != "" {
		return problem
	}
	if stmt.Negated {
		// Bash drops a negation from a backgrounded list, so the
		// rewrite would leave the foreground command negated and flip
		// its exit status.
		return jobAdvice
	}
	return ""
}
