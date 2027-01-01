//go:build !unix

// Package bwrap implements the bubblewrap executor for the bash tool.
//
// Bubblewrap needs Linux user namespaces, so on platforms without them the
// executor reports itself unavailable rather than running a command
// unconfined.
package bwrap

import (
	"context"
	"io"
	"time"

	pooexec "github.com/sdougbrown/poo/safety/exec"
)

// The names and defaults of the executor.
const (
	// Name is the executor's name, as the settings name it.
	Name = "bwrap"
	// CodeUnavailable is the code an unavailable executor reports.
	CodeUnavailable = "executor_unavailable"
	// ProbeTimeout bounds the check that the sandbox can be created.
	ProbeTimeout = 30 * time.Second
	// KillGrace is how long the sandbox has between SIGTERM and
	// SIGKILL.
	KillGrace = 2 * time.Second
)

// ReadyTimeout bounds the wait for bubblewrap's startup gate: a
// launcher that has not released the namespace child within it has
// stalled, and the start fails closed.
const ReadyTimeout = 10 * time.Second

// GateGrace bounds the wait for a ready report that is still in the
// status pipe when the launcher exits.
const GateGrace = 100 * time.Millisecond

// DefaultROBinds are the host paths the sandbox mounts read-only.
//
// The list is the plan's: the system's own directories, and nothing
// else. $HOME is not among them, so a command cannot read the
// operator's files unless the settings name them.
var DefaultROBinds = []string{"/usr", "/bin", "/lib", "/lib64", "/etc"}

// Masker expands the protected paths to mask.
//
// The executor asks it about every directory the sandbox mounts, not
// only the working directory: a path the operator protects inside a
// read-only or read-write bind has to be masked as well. The paths it
// returns are absolute; the executor masks the ones a bind reaches.
//
// A session's protected-path matcher satisfies it.
type Masker = pooexec.Masker

// Options configure the executor.
type Options struct {
	// Binary is the bwrap executable. Empty means the one on PATH.
	Binary string
	// Network says whether the sandbox shares the host's network
	// namespace. Nil and true share it; false gives the sandbox its
	// own empty one.
	Network *bool
	// ROBinds are the host paths mounted read-only. The default list
	// is used when it is empty.
	ROBinds []string
	// RWBinds are the host paths mounted read-write, besides the
	// command's working directory.
	RWBinds []string
	// Masker expands the protected paths to mask. Nil masks nothing.
	Masker Masker
}

// Executor runs a command in a bubblewrap sandbox.
//
// It never exists on this platform: New always reports the executor as
// unavailable.
type Executor struct{}

// New returns an unavailable error: bubblewrap needs Linux namespaces.
func New(Options) (*Executor, error) {
	return nil, &UnavailableError{Detail: "bubblewrap is only available on Linux"}
}

// Name is the executor's name.
func (e *Executor) Name() string { return Name }

// Capabilities reports that this platform cannot create the containment
// boundary, so no detach or process-tree guarantee is available.
func (e *Executor) Capabilities() pooexec.Capabilities {
	return pooexec.Capabilities{Detach: false, ProcessTree: pooexec.ProcessTreeUnsupported}
}

// Start reports the executor as unavailable.
func (e *Executor) Start(context.Context, pooexec.Command, io.Writer) (pooexec.Process, error) {
	return nil, &UnavailableError{Detail: "bubblewrap is only available on Linux"}
}

// UnavailableError is the error for an executor that cannot run.
//
// The code is the same for every cause: the executor is unavailable,
// whether the binary is missing or the namespaces cannot be created.
type UnavailableError struct {
	// Detail says what went wrong.
	Detail string
	// Err is the underlying error, if there is one.
	Err error
}

func (e *UnavailableError) Error() string {
	if e.Err == nil {
		return CodeUnavailable + ": " + e.Detail
	}
	return CodeUnavailable + ": " + e.Detail + ": " + e.Err.Error()
}

// Unwrap returns the underlying error.
func (e *UnavailableError) Unwrap() error { return e.Err }

// Code is the machine-readable name of the failure.
func (e *UnavailableError) Code() string { return CodeUnavailable }
