package bash

import (
	"encoding/json"
	"strings"

	"github.com/sdougbrown/poo/core"
	"mvdan.cc/sh/v3/syntax"
)

// BackgroundShorthand translates a single asynchronous list into a job request.
func (t *Tool) BackgroundShorthand(raw json.RawMessage) (json.RawMessage, error) {
	intent, err := t.ClassifyBackground(raw)
	return intent.Effective, err
}

// ClassifyBackground recognizes aliases before the core normalizes the call.
func (t *Tool) ClassifyBackground(raw json.RawMessage) (core.BackgroundIntent, error) {
	var intent core.BackgroundIntent
	raw = t.NormalizeArgs(raw)
	var args map[string]json.RawMessage
	var command string
	if json.Unmarshal(raw, &args) != nil || json.Unmarshal(args["command"], &command) != nil {
		return intent, nil
	}
	stmt, name, err := backgroundStatement(command)
	if err != nil || stmt == nil {
		return intent, err
	}
	switch name {
	case "setsid":
		if !t.detachSupported() {
			return intent, core.InvalidArgsf("%s", core.ErrDetachUnsupported)
		}
		if string(args[core.BackgroundArgName]) == "true" {
			return intent, core.InvalidArgsf(setsidBackgroundError)
		}
		return intent, nil
	case "nohup":
		if _, present := args[core.BackgroundArgName]; present {
			return intent, core.InvalidArgsf("bash: omit background: true or false for a nohup service")
		}
		if input := args["input"]; input != nil && string(input) != "null" {
			return intent, core.InvalidArgsf("bash: services do not accept stdin input")
		}
		intent.Service = true
	default:
		if problem := listProblem(stmt); problem != "" {
			return intent, refusal(problem)
		}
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
	intent.Effective, err = json.Marshal(args)
	return intent, err
}

// Only a single literal top-level call qualifies for service handling.
func backgroundStatement(command string) (*syntax.Stmt, string, error) {
	if !strings.Contains(command, "&") {
		return nil, "", nil
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) == 0 || !file.Stmts[len(file.Stmts)-1].Background {
		// Leave syntax errors and unsupported syntax to Bash.
		return nil, "", nil
	}
	if len(file.Stmts) != 1 {
		return nil, "", refusal(jobAdvice)
	}
	stmt := file.Stmts[0]
	if call, ok := stmt.Cmd.(*syntax.CallExpr); ok && !stmt.Negated && len(call.Args) > 0 {
		switch name := call.Args[0].Lit(); name {
		case "setsid", "nohup":
			return stmt, name, nil
		}
	}
	return stmt, "", nil
}

const (
	setsidBackgroundError = "bash: setsid cannot run with background: true"
	jobAdvice             = `bash: cannot turn this trailing & into a job; put the work in a separate call with "background": true and omit the trailing &`
	detachAdvice          = `bash: use "background": true for a session job, or launch a service in its own call with nohup CMD >./name.log 2>&1 & or setsid CMD </dev/null >/tmp/name.log 2>&1 &`
)

// refusal is the argument error a list the shell cannot hand to a job
// gets.
func refusal(advice string) error { return core.InvalidArgsf("%s", advice) }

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
			case "setsid", "nohup", "disown":
				problem = detachAdvice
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
