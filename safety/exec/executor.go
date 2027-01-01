// Package exec holds the contract a binary's executor fills: what a
// command is, how it starts and how it ends.
//
// A tool that runs commands takes an Executor rather than spawning
// processes itself, so a binary chooses the executors it links without
// the tool knowing where the command runs. The package also builds the
// child environment, less the names the operator scrubs.
//
// Argument names distinguish three layers: Argv is process argv, Args
// are CLI arguments, and Arguments are tool-call arguments.
package exec

import (
	"context"
	"errors"
	"io"
	"os"
	"time"
)

// ErrStdinIncomplete reports that not all stdin bytes were written to the pipe.
// A completed write does not prove that the command read the bytes.
//
// Wait reports it alongside the command's own wait error. errors.Is finds this
// error, and errors.As still finds the child's exit error. A command the executor
// stopped keeps the stop alone, so a cancellation is never reported as an
// input failure.
var ErrStdinIncomplete = errors.New("exec: stdin write was incomplete")

// PipeFlushGrace is the read deadline FlushPipes sets on the capture
// pipes before an executor's teardown closes them.
const PipeFlushGrace = 250 * time.Millisecond

// FlushPipes gives a teardown's drains a last bounded window before the
// pipes close: the command's process is gone, so bytes already in a
// pipe's buffer go to the sink when the drain is next scheduled, and a
// drain still blocked ends with the deadline instead of holding the
// close behind a writer that outlived the command.
func FlushPipes(pipes []*os.File) {
	for _, pipe := range pipes {
		_ = pipe.SetReadDeadline(time.Now().Add(PipeFlushGrace))
	}
}

// Executor runs the command a tool asks for.
//
// The tool does not spawn processes itself: it hands the command to an
// executor, and the executor decides where the command runs. A command
// that runs in a sandbox never sees the credentials the host tools
// use, because the sandbox is another process with another environment.
//
// An executor is chosen when the binary is built (which executors it
// links) and when the session is set up (which one it uses).
type Executor interface {
	// Name is the executor's name, as the settings name it.
	Name() string
	// Start runs the command and writes its output to out.
	//
	// The output of stdout and stderr is one stream unless the command
	// asks for them apart, so it arrives in the order the command
	// produced it. A writer that stops accepting the output does not
	// stop the command: the executor keeps reading and discards what
	// the writer will not take.
	//
	// The command's input, when Command names one, is written through
	// a pipe that ends at EOF. A write that cannot finish is reported
	// by Wait as ErrStdinIncomplete, alongside the
	// command's own outcome. A stopped command reports only the stop.
	//
	// The context ends the command: when it is done, the executor
	// stops the command the way Kill does. A context that has already
	// ended starts nothing: Start returns its error and no process.
	Start(ctx context.Context, c Command, out io.Writer) (Process, error)
}

// Command is what an executor runs.
type Command struct {
	// Argv is the command and its arguments, e.g.
	// ["/bin/bash", "-c", "ls -l"].
	Argv []string
	// Dir is the directory the command runs in.
	Dir string
	// Env is the command's environment, already scrubbed. A nil
	// environment means the command inherits the executor's own.
	Env []string
	// Stdin is the input written to the command's standard input. Nil
	// leaves the command reading the null device. A non-nil value,
	// including the empty string, is written in full before the stream
	// ends.
	Stdin *string
	// Stderr is where the command's error output goes, when the
	// caller needs the two streams apart. A nil writer keeps them
	// merged into out, interleaved in the order the command wrote
	// them.
	Stderr io.Writer
}

// Process is a command that is running.
type Process interface {
	// Wait waits for the command to finish and for everything it
	// started to die. It returns the command's exit code; a command
	// that was killed has none, and its code is negative.
	Wait() (exitCode int, err error)
	// Kill stops the command and everything it started.
	Kill()
	// Stopped reports that the command did not exit on its own: the
	// executor killed it, which it does when the context ends. Wait has
	// to have returned. A command that exited on its own keeps that
	// outcome, however long the teardown of what it left behind takes.
	Stopped() bool
}

// ErrProcessDetached is Wait's result when a service leaves containment.
var ErrProcessDetached = errors.New("exec: process detached")

// ServiceOptions configures a contained service launch.
type ServiceOptions struct {
	// StdoutFile receives standard output. Empty selects the null device.
	StdoutFile string
}

// ServiceProcess runs under session teardown until Detach commits.
type ServiceProcess interface {
	Process
	// Detach holds the process lock, verifies the service is still running
	// and calls onCommit with the receipt. An error aborts promotion and
	// leaves teardown armed. Success disarms teardown before waking Wait
	// with (0, ErrProcessDetached); the executor still reaps the leader.
	Detach(onCommit func(receipt string) error) (string, error)
	// DetachedReceipt returns the committed receipt, or "" before commit.
	DetachedReceipt() string
}

// ServiceStarter starts a service in a new session (Setsid), without pipes
// and with stdin on the null device. Unless Detach commits, cancellation
// and natural leader exit both tear down the process group. Descendants
// that explicitly leave the group escape this teardown.
type ServiceStarter interface {
	StartService(ctx context.Context, c Command, opts ServiceOptions) (ServiceProcess, error)
}

// SignaledProcess is optionally implemented by a Process that can report
// the signal that terminated the command.
type SignaledProcess interface {
	// Signal returns the terminating signal name (for example "SIGKILL"
	// or "SIGSEGV"), or the empty string when the command exited normally
	// or the signal is unknown. Wait has to have returned.
	//
	// A command the executor stopped died by a signal too, and Signal then
	// names the executor's own kill. Read Stopped first when the question
	// is whether the command died on its own.
	Signal() string
}

// DetachedOptions holds what a detached launch needs from the executor.
type DetachedOptions struct {
	// Foreground runs the command in the foreground of the call and
	// waits for it, instead of reaping it outside the call. A shell
	// command that starts its own session sets it so the call's
	// teardown cannot kill the service before it creates the session.
	Foreground bool
	// StdoutFile is the file the executor opens for standard output when
	// the command names no stdout redirect. Empty leaves stdout on the
	// null device.
	StdoutFile string
}

// DetachedResult is what a detached launch produced.
type DetachedResult struct {
	// Output is the launch report, such as the detached process's PID.
	Output string
	// Stderr is a diagnostic for a launch that failed without an error.
	Stderr string
	// ExitCode is the command's exit status when the launch waited for
	// the command in the foreground.
	ExitCode int
}

// Detacher is optionally implemented by an Executor that can launch a
// detached service: a command that outlives the call that started it.
//
// A detached launch never inherits capture pipes: unset streams on the
// process use the null device, and the shell applies the caller's
// redirects.
type Detacher interface {
	// LaunchDetached launches the command detached from the call's
	// process group and returns the launch report. A context that has
	// already ended starts nothing. When opts.Foreground is false, ctx
	// bounds only the launch; the caller cancels it when the call returns,
	// so the detached service must not be tied to ctx.
	LaunchDetached(ctx context.Context, c Command, opts DetachedOptions) (DetachedResult, error)
}

// ProcessTreeGuarantee reports how an executor ends the processes a
// command starts.
type ProcessTreeGuarantee uint8

const (
	// ProcessTreeUnsupported reports that the executor makes no whole-tree
	// teardown guarantee.
	ProcessTreeUnsupported ProcessTreeGuarantee = iota
	// ProcessTreeGroup reports that teardown covers the command's process
	// group; a descendant that leaves the group can survive.
	ProcessTreeGroup
	// ProcessTreeEnforced reports an OS-enforced execution boundary whose
	// teardown ends every descendant, including one that left the process
	// group or session.
	ProcessTreeEnforced
)

// Capabilities reports what an Executor supports beyond running a command.
type Capabilities struct {
	// Detach reports that the executor permits detaching: a detached
	// launch, or a service promoted out of the session lifetime when the
	// executor also implements ServiceStarter.
	Detach bool
	// ProcessTree reports the executor's whole-tree teardown guarantee.
	ProcessTree ProcessTreeGuarantee
}

// CapabilityReporter is optionally implemented by an Executor that reports
// its capabilities explicitly. An Executor without it gets the capabilities
// CapabilitiesOf derives from its optional interfaces.
type CapabilityReporter interface {
	Capabilities() Capabilities
}

// CapabilitiesOf returns the capabilities an executor reports.
//
// An Executor that implements CapabilityReporter answers for itself.
// Otherwise detach is available when the executor implements Detacher or
// ServiceStarter, so an executor written before capability reporting keeps
// its behavior. A CapabilityReporter can deny detach even while
// implementing those contracts. Service promotion additionally requires
// ServiceStarter.
func CapabilitiesOf(e Executor) Capabilities {
	if r, ok := e.(CapabilityReporter); ok {
		return r.Capabilities()
	}
	_, detacher := e.(Detacher)
	_, starter := e.(ServiceStarter)
	return Capabilities{Detach: detacher || starter}
}

// Masker expands the protected paths to mask.
//
// A sandbox asks it about every directory the sandbox mounts, not only the
// working directory, so a path the operator protects inside a read-only or
// read-write bind is masked as well. The paths it returns are absolute; the
// executor masks the ones a bind reaches.
type Masker interface {
	// Expand returns the protected paths at or under root.
	Expand(root string) ([]string, error)
}

// maskerContextKey keeps a per-call masker on the execution context.
type maskerContextKey struct{}

// WithMasker attaches a per-call protected-path masker to ctx. A sandboxed
// executor uses it for that call instead of its configured masker, so a host
// can apply the effective policy of one request without mutating shared
// executor options.
func WithMasker(ctx context.Context, masker Masker) context.Context {
	if masker == nil {
		return ctx
	}
	return context.WithValue(ctx, maskerContextKey{}, masker)
}

// MaskerFromContext returns the per-call masker attached to ctx, or nil.
func MaskerFromContext(ctx context.Context) Masker {
	masker, _ := ctx.Value(maskerContextKey{}).(Masker)
	return masker
}

// Options are what a constructor is given.
type Options struct {
	// Masker expands the protected paths to mask. It is nil when the
	// session protects nothing.
	Masker Masker
	// Sandbox holds the options a sandboxing executor needs.
	//
	// The settings name the sandbox's own options: the network, the
	// binds and the paths to mask. The executor that is a sandbox
	// reads them, and the executor that is not ignores them.
	Sandbox SandboxOptions
}

// SandboxOptions holds a sandbox's options.
//
// The options are plain data, so the executor that is a sandbox reads
// them without the tool package knowing what a sandbox is.
type SandboxOptions struct {
	// Network says whether the sandbox shares the host's network
	// namespace. Nil and true share it; false gives the sandbox its
	// own empty one.
	Network *bool
	// ROBinds are the host paths the sandbox mounts read-only.
	ROBinds []string
	// RWBinds are the host paths the sandbox mounts read-write.
	RWBinds []string
}
