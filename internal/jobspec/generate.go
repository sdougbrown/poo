// Package jobspec defines job action capabilities and argument rules.
package jobspec

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

//go:generate go run github.com/umpire-tools/umpire-go-gen@v0.3.1 -i jobs.umpire.json -output-file jobs_gen.go -pkg jobspec -fields JobsFields -conditions JobsConditions

// AllowedActions lists the actions available before a job is selected.
func AllowedActions(canDetach bool) []string {
	avail := Check(JobsFields{}, JobsConditions{CanDetach: canDetach, AllowSideEffects: true}, JobsFields{})
	var actions []string
	if avail.List.Enabled {
		actions = append(actions, "list")
	}
	if avail.Inspect.Enabled {
		actions = append(actions, "inspect")
	}
	if avail.Cancel.Enabled {
		actions = append(actions, "cancel")
	}
	if avail.Detach.Enabled {
		actions = append(actions, "detach")
	}
	if avail.Yield.Enabled {
		actions = append(actions, "yield")
	}
	return actions
}

// ActionIsSideEffecting classifies a selected action independently of availability.
func ActionIsSideEffecting(action string) bool {
	return action == "detach" && !Check(JobsFields{}, JobsConditions{CanDetach: true}, JobsFields{}).DetachEffect.Enabled
}

// HasSideEffects reports whether any offered action has side effects.
func HasSideEffects(canDetach bool) bool {
	return slices.ContainsFunc(AllowedActions(canDetach), ActionIsSideEffecting)
}

// Validate defaults an omitted action to list. Explicit empty arguments are not defaults.
func Validate(action *string, job *string, canDetach bool) (resolvedAction string, resolvedJob string, err error) {
	return ValidateWithTimeout(action, job, false, canDetach)
}

// ValidateWithTimeout validates action, job, and whether a timeout argument was supplied.
func ValidateWithTimeout(action *string, job *string, hasTimeout bool, canDetach bool) (resolvedAction string, resolvedJob string, err error) {
	resolvedAction = "list"
	if action != nil {
		resolvedAction = *action
	}
	var fields JobsFields
	switch resolvedAction {
	case "list":
		fields.List = new(true)
	case "inspect":
		fields.Inspect, fields.JobTarget = new(true), new(true)
	case "cancel":
		fields.Cancel, fields.JobTarget = new(true), new(true)
	case "detach":
		fields.Detach, fields.JobTarget = new(true), new(true)
	case "yield":
		fields.Yield = new(true)
	default:
		return "", "", fmt.Errorf("jobs action must be one of: %s", strings.Join(AllowedActions(canDetach), ", "))
	}
	// The generated present test checks the pointer, not the string.
	if job != nil && *job != "" {
		fields.Job, resolvedJob = job, *job
	}
	if hasTimeout {
		t := "set"
		fields.Timeout = &t
	}
	conditions := JobsConditions{CanDetach: canDetach, AllowSideEffects: true}
	avail := Check(fields, conditions, JobsFields{})
	var failed string
	switch {
	case fields.Detach != nil && !avail.Detach.Enabled:
		failed = "detach"
	case job != nil && !avail.Job.Enabled:
		failed = "job"
	case hasTimeout && !avail.Timeout.Enabled:
		failed = "timeout"
	case fields.JobTarget != nil && !avail.JobTarget.Enabled:
		failed = "job_target"
	default:
		return resolvedAction, resolvedJob, nil
	}
	return "", "", errors.New(*Challenge(failed, fields, conditions, JobsFields{}).Status.Reason)
}
