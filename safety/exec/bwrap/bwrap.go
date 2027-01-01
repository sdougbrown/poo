//go:build unix

// Package bwrap implements the bubblewrap executor for the bash tool.
//
// The executor runs a command in a bubblewrap sandbox: a namespace of
// its own, with a filesystem of its own and, unless the network is
// cut, the host's network.
//
// The sandbox is not a security boundary against hostile code. It keeps
// a model's commands inside the task: the kernel is the host's, and
// with the network on, the network is the host's too. docs/operations/sandbox.md
// says what it contains and what it does not.
//
// The command's exit status is the shell's. A command that dies from a
// signal has no exit status, and the executor reports it as one: the
// sandbox runs the command under a small helper that reports the wait
// status on a side channel, so a signal death is not confused with an
// exit of 128 plus the signal.
package bwrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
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

// The file descriptors the sandbox's helper and bubblewrap report on.
const (
	// statusFD is the descriptor the helper writes the command's wait
	// status to.
	statusFD = 3
	// jsonStatusFD is the descriptor bubblewrap writes its status to.
	jsonStatusFD = 4
	// parentFD is the descriptor the helper watches for the executor's
	// death.
	parentFD = 5
	// payloadEnvFD is the descriptor the executor writes the payload
	// environment to; the helper reads it inside containment.
	payloadEnvFD = 6
	// helperArg is the first argument the helper is invoked with.
	helperArg = "__poo_bwrap_helper__"
	// helperPath is where the helper is bound inside the sandbox.
	helperPath = "/run/poo-bwrap/helper"
	// resolveBind is the resolver's directory, mounted read-only when
	// the host has one.
	resolveBind = "/run/systemd/resolve"
)

// launcherEnv returns the fixed, host-controlled environment for the
// trusted launcher and helper. It never includes the caller's request
// environment or the host process environment: the payload environment
// travels separately on payloadEnvFD and is installed only inside
// containment.
func launcherEnv() []string {
	return append([]string{"PATH=/usr/bin:/bin"}, raceLauncherEnv()...)
}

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
type Executor struct {
	// initialized reports that New constructed the executor and its startup
	// probe succeeded. A zero-value or nil executor never claims containment.
	initialized bool
	// gateTimeout bounds the startup gate's wait; tests bound it short.
	gateTimeout time.Duration
	binary      string
	// opts is the effective configuration frozen when New built the
	// executor: caller-owned bind slices and the network value are copied,
	// and the default read-only binds are captured at that moment.
	opts Options

	// masksMu guards the read-only bind expansion cache: immutable
	// system binds under the executor's configured masker may be reused,
	// while the writable root and any per-call masker are always fresh.
	masksMu   sync.Mutex
	maskCache map[string][]string
}

// New returns a bwrap executor.
//
// The construction fails when the binary is missing or when the
// namespaces cannot be created: an executor that cannot run is
// reported, never replaced with a weaker one. A session that asked for
// this executor must not run its commands unconfined instead.
func New(opts Options) (*Executor, error) {
	binary := opts.Binary
	if binary == "" || !strings.ContainsRune(binary, filepath.Separator) {
		name := binary
		if name == "" {
			name = "bwrap"
		}
		found, err := exec.LookPath(name)
		if err != nil {
			return nil, &UnavailableError{
				Detail: "bubblewrap is not installed",
				Err:    err,
			}
		}
		binary = found
	}
	if !filepath.IsAbs(binary) {
		abs, err := filepath.Abs(binary)
		if err != nil {
			return nil, &UnavailableError{
				Detail: "bubblewrap cannot create the sandbox's namespaces",
				Err:    err,
			}
		}
		binary = abs
	}
	effective := freezeOptions(opts)
	if len(effective.ROBinds) == 0 {
		effective.ROBinds = append([]string(nil), DefaultROBinds...)
	}
	executor := &Executor{binary: binary, opts: effective, maskCache: map[string][]string{}, gateTimeout: ReadyTimeout}
	if err := executor.probe(); err != nil {
		return nil, &UnavailableError{
			Detail: "bubblewrap cannot run the sandbox's strict launch path",
			Err:    err,
		}
	}
	executor.initialized = true
	return executor, nil
}

// freezeOptions copies the effective launch options so later changes to the
// caller's bind slices or network value do not change the executor.
func freezeOptions(opts Options) Options {
	frozen := Options{
		Binary: opts.Binary,
		Masker: opts.Masker,
	}
	if opts.Network != nil {
		value := *opts.Network
		frozen.Network = &value
	}
	if len(opts.ROBinds) > 0 {
		frozen.ROBinds = append([]string(nil), opts.ROBinds...)
	}
	if len(opts.RWBinds) > 0 {
		frozen.RWBinds = append([]string(nil), opts.RWBinds...)
	}
	return frozen
}

// Name is the executor's name.
func (e *Executor) Name() string { return Name }

// Capabilities reports that the sandbox owns the whole process tree and
// never detaches a command from its call. An executor that did not come from
// a successful New reports no containment boundary.
func (e *Executor) Capabilities() pooexec.Capabilities {
	if e == nil || !e.initialized {
		return pooexec.Capabilities{Detach: false, ProcessTree: pooexec.ProcessTreeUnsupported}
	}
	return pooexec.Capabilities{Detach: false, ProcessTree: pooexec.ProcessTreeEnforced}
}

// Start runs the command in a sandbox.
//
// The command sees the read-only system directories, its working
// directory read-write, and the extra read-write binds. Nothing else of
// the filesystem is there, and $HOME is not mounted unless a bind names
// it.
//
// The output of stdout and stderr goes to out as one stream, unless the
// command names a writer for stderr: then the two streams are captured
// apart. The command's input reaches it through a pipe that ends at EOF.
// A context that has already ended starts nothing: Start returns
// its error and no sandbox.
func (e *Executor) Start(ctx context.Context, c pooexec.Command, out io.Writer) (pooexec.Process, error) {
	if e == nil || !e.initialized {
		return nil, &UnavailableError{Detail: "the executor was not initialized by New"}
	}
	return e.start(ctx, c, out)
}

// start is the launch path shared by Start and the construction probe.
func (e *Executor) start(ctx context.Context, c pooexec.Command, out io.Writer) (pooexec.Process, error) {
	if len(c.Argv) == 0 {
		return nil, errors.New("bwrap: the command has no arguments")
	}
	// The sandbox is a process of its own, so a context that is over
	// before it starts would still let a fast command run first.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// An empty directory means the caller's own, and the sandbox binds
	// it under its own name.
	if c.Dir == "" {
		dir, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("bwrap: the working directory: %w", err)
		}
		c.Dir = dir
	}
	callMasker := pooexec.MaskerFromContext(ctx)
	masker := e.opts.Masker
	cacheRO := callMasker == nil
	if callMasker != nil {
		if masker == nil {
			masker = callMasker
		} else {
			masker = composedMasker{masker, callMasker}
		}
	}
	args, err := e.args(c, masker, cacheRO)
	if err != nil {
		return nil, err
	}
	payloadEnv := c.Env
	if payloadEnv == nil {
		payloadEnv = launcherEnv()
	}
	encodedEnv, err := json.Marshal(payloadEnv)
	if err != nil {
		return nil, fmt.Errorf("bwrap: encoding the payload environment: %w", err)
	}

	cmd := exec.Command(e.binary, args...)
	cmd.Dir = c.Dir
	// A nil Stdin makes the sandbox read from the null device.
	cmd.Stdin = nil
	// The trusted launcher gets only the minimal host-controlled
	// environment. The payload environment travels on its own descriptor
	// and is installed by the helper inside containment.
	cmd.Env = launcherEnv()
	// The sandbox runs in its own process group, so the whole group can
	// be signalled at once, and on Linux the parent-death signal ties
	// bubblewrap to poo.
	cmd.SysProcAttr = sysProcAttr()

	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	statusR, statusW, err := os.Pipe()
	if err != nil {
		pr.Close()
		pw.Close()
		return nil, err
	}
	jsonR, jsonW, err := os.Pipe()
	if err != nil {
		pr.Close()
		pw.Close()
		statusR.Close()
		statusW.Close()
		return nil, err
	}
	// The parent-death pipe is the sandbox's tie to poo. The helper holds
	// the read end and poo the write end, so the kernel tells the helper
	// when poo ends, whatever ends it.
	parentR, parentW, err := os.Pipe()
	if err != nil {
		pr.Close()
		pw.Close()
		statusR.Close()
		statusW.Close()
		jsonR.Close()
		jsonW.Close()
		return nil, err
	}
	// The payload environment pipe carries the final environment into
	// the sandbox without putting it in the launcher's environment or
	// argv.
	envR, envW, err := os.Pipe()
	if err != nil {
		pr.Close()
		pw.Close()
		statusR.Close()
		statusW.Close()
		jsonR.Close()
		jsonW.Close()
		parentR.Close()
		parentW.Close()
		return nil, err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw
	var errPr, errW *os.File
	if c.Stderr != nil {
		errPr, errW, err = os.Pipe()
		if err != nil {
			pr.Close()
			pw.Close()
			statusR.Close()
			statusW.Close()
			jsonR.Close()
			jsonW.Close()
			parentR.Close()
			parentW.Close()
			envR.Close()
			envW.Close()
			return nil, err
		}
		cmd.Stderr = errW
	}
	// The input is written through a pipe of its own, never through
	// the runtime's copy, which Wait cannot bound.
	var stdin *pooexec.StdinPipe
	if c.Stdin != nil {
		stdin, err = pooexec.NewStdinPipe(*c.Stdin)
		if err != nil {
			pr.Close()
			pw.Close()
			if errW != nil {
				errPr.Close()
				errW.Close()
			}
			statusR.Close()
			statusW.Close()
			jsonR.Close()
			jsonW.Close()
			parentR.Close()
			parentW.Close()
			envR.Close()
			envW.Close()
			return nil, err
		}
		cmd.Stdin = stdin.Reader()
	}
	cmd.ExtraFiles = []*os.File{statusW, jsonW, parentR, envR}

	closeLaunch := func() {
		pr.Close()
		pw.Close()
		if errW != nil {
			errPr.Close()
			errW.Close()
		}
		statusR.Close()
		statusW.Close()
		jsonR.Close()
		jsonW.Close()
		parentR.Close()
		parentW.Close()
		envR.Close()
		envW.Close()
		if stdin != nil {
			stdin.Abort()
		}
	}
	// Preparation above can be slow, so the context is checked again at the
	// launch boundary: an ended context starts no launcher at all.
	if err := ctx.Err(); err != nil {
		closeLaunch()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		closeLaunch()
		return nil, err
	}
	// The parent's copies of the write ends are closed, so the pipes
	// reach EOF once every writer is gone.
	pw.Close()
	if errW != nil {
		errW.Close()
	}
	statusW.Close()
	jsonW.Close()
	parentR.Close()
	envR.Close()
	go func() {
		_, _ = envW.Write(encodedEnv)
		_ = envW.Close()
	}()
	if stdin != nil {
		stdin.CloseReader()
	}

	pipes := []*os.File{pr}
	writers := []io.Writer{out}
	if errPr != nil {
		pipes = append(pipes, errPr)
		writers = append(writers, c.Stderr)
	}
	drains := make([]chan struct{}, 0, len(pipes))
	for i, pipe := range pipes {
		drained := make(chan struct{})
		drains = append(drains, drained)
		go func(pipe *os.File, w io.Writer) {
			defer close(drained)
			_, _ = io.Copy(w, pipe)
		}(pipe, writers[i])
	}

	done := make(chan struct{})
	waited := make(chan error, 1)

	p := &process{
		cmd:        cmd,
		pipes:      pipes,
		statusR:    statusR,
		jsonR:      jsonR,
		parentW:    parentW,
		waited:     waited,
		drains:     drains,
		stdin:      stdin,
		done:       done,
		finished:   make(chan struct{}),
		statusDone: make(chan struct{}),
		childDone:  make(chan struct{}),
		gated:      make(chan struct{}),
	}
	// The status readers run from here on: the gate wait below needs
	// the helper's ready report, and a command that ends early still
	// has its reports read. The wait and the context watcher start
	// here too, so a sandbox that dies before the gate is reaped and
	// torn down either way.
	go p.readStatus()
	go p.readJSONStatus()
	go func() {
		err := cmd.Wait()
		close(done)
		waited <- err
	}()
	go func() {
		// The context ends the sandbox: a cancelled run must not
		// leave one behind.
		select {
		case <-ctx.Done():
			p.Kill()
		case <-p.finished:
		}
	}()
	// Start waits for the sandbox's own init to report that it is
	// running. The helper writes its ready report as its first act
	// past bubblewrap's startup gate: a launcher that dies during its
	// own startup would otherwise strand the namespace child on the
	// gate, which is an eventfd and never reports a death the way a
	// pipe would. Once the report is in, the helper's parent watch is
	// armed, and the sandbox ends when the owner ends, however the
	// owner ends. A sandbox that died on the way up is an EOF; the
	// deadline below covers a stalled launcher.
	select {
	case <-p.gated:
	case <-p.childDone:
		// The launcher's status stream ended. The helper's ready report
		// may still be in the status pipe — the kernel holds it until
		// the status reader decodes it — so the branch waits a bounded
		// moment for the gate before it declares the startup failed.
		select {
		case <-p.gated:
		case <-time.After(GateGrace):
			// The launcher left the namespace child held on the gate:
			// the gate is an eventfd and never reports the launcher's
			// death, so the whole pre-gate process group goes with
			// the kill, and the sandbox never starts.
			p.mu.Lock()
			p.exited = true
			p.mu.Unlock()
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-p.done
			p.closePipes()
			if stdin != nil {
				stdin.Wait()
			}
			close(p.finished)
			return nil, fmt.Errorf("bwrap: the launcher died before the sandbox passed its startup gate")
		}
	case <-ctx.Done():
		// The context watcher started above takes the kill; the wait
		// reports what became of the sandbox.
	case <-time.After(e.gateTimeout):
		// The sandbox never made it past its startup gate. A launcher
		// killed before the release leaves the namespace child behind,
		// so the whole pre-gate process group goes with it.
		p.mu.Lock()
		p.exited = true
		p.mu.Unlock()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-p.done
		p.closePipes()
		if stdin != nil {
			stdin.Wait()
		}
		close(p.finished)
		return nil, fmt.Errorf("bwrap: the sandbox did not pass its startup gate within %s", e.gateTimeout)
	}

	return p, nil
}

// args returns the bubblewrap arguments for a command.
func (e *Executor) args(c pooexec.Command, masker Masker, cacheRO bool) ([]string, error) {
	helper, err := helperExecutable()
	if err != nil {
		return nil, err
	}
	args := []string{
		// Every namespace the sandbox can have, so the command cannot
		// see the host's processes, its cgroups or its host name.
		"--unshare-all",
		// The sandbox ends when the process that started it ends, so
		// a crash does not leave a sandbox behind.
		"--die-with-parent",
		// A session of its own, so the command's processes are not in
		// the caller's process group.
		"--new-session",
		// The helper is the sandbox's init, so the namespace lives
		// exactly as long as the helper does. Bubblewrap's own init is
		// a process between the sandbox and the command, and a parent
		// that dies while it starts up leaves it behind.
		"--as-pid-1",
		// A fresh /proc, /dev and /tmp: the command sees its own
		// processes and nobody else's.
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
		// The helper reports on its own file descriptors.
		"--json-status-fd", fmt.Sprintf("%d", jsonStatusFD),
	}
	if e.opts.Network == nil || *e.opts.Network {
		// The network is the host's, unless the settings cut it.
		args = append(args, "--share-net")
	}
	for _, path := range e.roBinds() {
		args = append(args, "--ro-bind-try", path, path)
	}
	// The resolver's directory, when the host's resolver keeps its
	// configuration there: /etc/resolv.conf is often a link into it,
	// and a name that does not resolve is a broken network.
	args = append(args, "--ro-bind-try", resolveBind, resolveBind)
	// The working directory is the one place the command may write.
	args = append(args, "--bind", c.Dir, c.Dir)
	for _, path := range e.opts.RWBinds {
		args = append(args, "--bind", path, path)
	}
	masks, err := e.masks(c.Dir, masker, cacheRO)
	if err != nil {
		return nil, err
	}
	for _, mask := range masks {
		args = append(args, mask...)
	}
	// The helper is mounted after the masks, so a protected path cannot
	// hide it. Only the helper is exposed: the rest of its directory is
	// the sandbox's own.
	args = append(args, "--ro-bind", helper, helperPath)
	args = append(args, "--chdir", c.Dir)
	args = append(args, "--", helperPath, helperArg)
	args = append(args, c.Argv...)
	return args, nil
}

// helperExecutable returns the binary the sandbox's helper runs.
//
// The helper is the running binary in its helper mode: a separate binary
// would have to be installed beside poo, and a shell cannot tell a signal
// death from an exit of 128 plus the signal.
func helperExecutable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("bwrap: finding the helper's binary: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("bwrap: resolving the helper's binary %s: %w", path, err)
	}
	return resolved, nil
}

// roBinds returns the frozen read-only binds captured at construction.
func (e *Executor) roBinds() []string {
	return e.opts.ROBinds
}

// composedMasker expands every masker it holds, so a per-call masker adds to
// the executor's configured protections instead of replacing them.
type composedMasker []Masker

func (m composedMasker) Expand(root string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, masker := range m {
		if masker == nil {
			continue
		}
		paths, err := masker.Expand(root)
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			if path == "" || seen[path] {
				continue
			}
			seen[path] = true
			out = append(out, path)
		}
	}
	return out, nil
}

// masks returns the arguments that hide the protected paths.
//
// A path inside a bound directory is masked by mounting an empty tmpfs or
// device over it. A symlink is masked at the path it reaches, because a
// mount cannot land on a link. A path outside every bound directory is not
// in the sandbox at all, so there is nothing to mask. The masker is asked
// about every bind, not only the working directory, so protected paths in
// read-only and read-write binds are masked too.
func (e *Executor) masks(root string, masker Masker, cacheRO bool) ([][]string, error) {
	if masker == nil {
		return nil, nil
	}
	paths, err := e.expandBinds(root, masker, cacheRO)
	if err != nil {
		return nil, err
	}
	paths = append([]string(nil), paths...)
	// The shortest path first, so a directory is masked before the
	// files inside it, and a file inside a masked directory is not
	// masked again.
	sort.Slice(paths, func(i, j int) bool { return len(paths[i]) < len(paths[j]) })

	var out [][]string
	var hidden []string
	for _, path := range paths {
		path, ok := e.destination(path, root)
		if !ok || underAny(hidden, path) {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			// A path that is not there cannot be read either.
			continue
		}
		if info.IsDir() {
			out = append(out, []string{"--tmpfs", path})
			hidden = append(hidden, path)
			continue
		}
		out = append(out, []string{"--dev-bind", "/dev/null", path})
	}
	return out, nil
}

// destination returns the path to mask for one masker path, and whether
// the sandbox holds that path.
//
// A mount cannot land on a symlink, so a link is masked at the path it
// reaches: that is the path a command reads through it. A target outside
// every bind is not in the sandbox at all, and needs no mount; a link that
// cannot be resolved is not masked either. A bind's own path is the
// exception: the sandbox creates a directory of that name for the mount,
// so a bind whose host path is a symlink is still masked by name.
func (e *Executor) destination(path, root string) (string, bool) {
	if path == "" {
		return "", false
	}
	if !e.isBind(path, root) {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return "", false
			}
			path = target
		}
	}
	if !e.bound(path, root) {
		return "", false
	}
	return path, true
}

// isBind reports whether a path is one of the directories the sandbox
// mounts.
func (e *Executor) isBind(path, root string) bool {
	if path == root || path == resolveBind {
		return true
	}
	for _, dir := range e.roBinds() {
		if dir == path {
			return true
		}
	}
	return slices.Contains(e.opts.RWBinds, path)
}

// expandBinds returns the protected paths the sandbox's binds reach.
//
// Only the immutable read-only binds under the executor's configured
// masker are cached. The writable working root and read-write binds are
// expanded fresh for every command, and a per-call masker is never cached:
// workspace contents change and request policies differ between calls.
func (e *Executor) expandBinds(root string, masker Masker, cacheRO bool) ([]string, error) {
	type bindExpansion struct {
		dir    string
		cached bool
	}
	binds := make([]bindExpansion, 0, len(e.roBinds())+len(e.opts.RWBinds)+2)
	binds = append(binds, bindExpansion{dir: root})
	for _, dir := range e.roBinds() {
		binds = append(binds, bindExpansion{dir: dir, cached: cacheRO})
	}
	for _, dir := range e.opts.RWBinds {
		binds = append(binds, bindExpansion{dir: dir})
	}
	binds = append(binds, bindExpansion{dir: resolveBind, cached: cacheRO})

	var out []string
	for _, bind := range binds {
		if bind.dir == "" {
			continue
		}
		paths := []string(nil)
		ok := false
		if bind.cached {
			paths, ok = e.cachedMasks(bind.dir)
		}
		if !ok {
			expanded, err := masker.Expand(bind.dir)
			if err != nil {
				return nil, fmt.Errorf("bwrap: expanding the protected paths under %s: %w", bind.dir, err)
			}
			paths = append([]string(nil), expanded...)
			if bind.cached {
				e.cacheMasks(bind.dir, paths)
			}
		}
		out = append(out, paths...)
	}
	return out, nil
}

// cachedMasks returns a bind's expansion, when it has one.
func (e *Executor) cachedMasks(dir string) ([]string, bool) {
	e.masksMu.Lock()
	defer e.masksMu.Unlock()
	paths, ok := e.maskCache[dir]
	return paths, ok
}

// cacheMasks remembers a bind's expansion.
func (e *Executor) cacheMasks(dir string, paths []string) {
	e.masksMu.Lock()
	defer e.masksMu.Unlock()
	if e.maskCache == nil {
		e.maskCache = map[string][]string{}
	}
	e.maskCache[dir] = paths
}

// bound reports whether a path is inside one of the directories the
// sandbox mounts.
func (e *Executor) bound(path, root string) bool {
	dirs := make([]string, 0, len(e.roBinds())+len(e.opts.RWBinds)+2)
	dirs = append(dirs, root)
	dirs = append(dirs, e.roBinds()...)
	dirs = append(dirs, e.opts.RWBinds...)
	dirs = append(dirs, resolveBind)
	for _, dir := range dirs {
		if dir != "" && under(dir, path) {
			return true
		}
	}
	return false
}

// under reports whether a path is inside a directory.
func under(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// underAny reports whether a path is inside one of the directories.
func underAny(dirs []string, path string) bool {
	for _, dir := range dirs {
		if under(dir, path) {
			return true
		}
	}
	return false
}

// probe checks that the configured binary can run the actual strict launch
// path: the PID-1 helper, the status channels, the parent watch, the working
// root mount and the executor's options. A backend that only supports a
// trivial /bin/true sandbox fails here, before a listener can bind.
func (e *Executor) probe() error {
	dir, err := os.MkdirTemp("", "poo-bwrap-probe-")
	if err != nil {
		return fmt.Errorf("creating the probe working directory: %w", err)
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(context.Background(), ProbeTimeout)
	defer cancel()
	process, err := e.start(ctx, pooexec.Command{
		Argv: []string{"/bin/true"},
		Dir:  dir,
		Env:  []string{},
	}, io.Discard)
	if err != nil {
		return err
	}
	code, waitErr := process.Wait()
	if waitErr != nil {
		return waitErr
	}
	if process.Stopped() {
		return errors.New("the probe sandbox was stopped before it finished")
	}
	if code != 0 {
		return fmt.Errorf("the probe command exited with code %d", code)
	}
	return nil
}

// process is a sandbox that is running.
type process struct {
	cmd *exec.Cmd
	// pipes are the read ends of the capture, one per stream.
	pipes   []*os.File
	statusR *os.File
	jsonR   *os.File
	// parentW is the write end of the parent-death pipe. Closing it
	// tells the helper that poo is ending.
	parentW *os.File
	waited  chan error
	// drains report that a stream has been read to its end.
	drains []chan struct{}
	// stdin holds the command's input pipe. Nil leaves it on the
	// null device.
	stdin *pooexec.StdinPipe
	// done is closed when the sandbox's own process has been reaped.
	done chan struct{}
	// finished is closed when the wait is over, so the context watcher
	// stops.
	finished chan struct{}
	// statusDone and childDone are closed when the helper's report and
	// bubblewrap's child pid have been read.
	statusDone chan struct{}
	childDone  chan struct{}
	// gated is closed when the helper's ready report arrives — the
	// helper's first act past bubblewrap's startup gate.
	gated chan struct{}
	// waitOnce keeps the teardown to one run.
	waitOnce sync.Once

	mu sync.Mutex
	// exited reports that the sandbox has ended. A kill after that
	// would signal a process that may belong to another one by now.
	exited bool
	// stopping reports that a kill is taking the sandbox, rather than
	// the command exiting on its own.
	stopping bool
	// stopped reports that a kill took the command. It is decided when
	// the sandbox's own process is reaped.
	stopped bool
	code    int
	signal  string
	err     error
	// status is what the helper reported about the command's wait.
	status statusReport
	// childPID is bubblewrap's child in the host's pid space: the
	// helper, which is the process a graceful kill signals.
	childPID int
}

// statusReport is the wait status the helper writes.
type statusReport struct {
	// Started is the helper's own ready report: it is written once the
	// helper runs and its parent watch is armed.
	Started bool `json:"started,omitempty"`
	// Exit is the command's exit status.
	Exit *int `json:"exit,omitempty"`
	// Signal is the signal that killed the command.
	Signal *int `json:"signal,omitempty"`
}

// jsonStatus is one document of bubblewrap's status stream.
type jsonStatus struct {
	// ChildPID is the host pid of the sandbox's child.
	ChildPID int `json:"child-pid,omitempty"`
}

// readStatus reads the helper's report.
func (p *process) readStatus() {
	defer close(p.statusDone)
	defer p.statusR.Close()
	dec := json.NewDecoder(p.statusR)
	for {
		var report statusReport
		if err := dec.Decode(&report); err != nil {
			return
		}
		if report.Started {
			// The helper's first act past the sandbox's startup gate:
			// its parent watch is armed, so an owner that ends from here
			// on still ends the sandbox.
			select {
			case <-p.gated:
			default:
				close(p.gated)
			}
			continue
		}
		p.mu.Lock()
		p.status = report
		p.mu.Unlock()
	}
}

// readJSONStatus reads bubblewrap's status stream.
//
// The first document names the child, which is the process a graceful kill
// signals. The stream is drained to the end so bubblewrap never blocks on
// it.
func (p *process) readJSONStatus() {
	defer close(p.childDone)
	defer p.jsonR.Close()
	dec := json.NewDecoder(p.jsonR)
	for {
		var status jsonStatus
		if err := dec.Decode(&status); err != nil {
			return
		}
		if status.ChildPID > 0 {
			p.mu.Lock()
			p.childPID = status.ChildPID
			p.mu.Unlock()
		}
	}
}

// Wait waits for the sandbox to end and for everything in it to die.
//
// The exit code is the command's. A command that was killed has none, and
// its code is negative, whichever executor ran it: the helper reports the
// signal on a side channel, so an exit of 128 plus the signal is not
// mistaken for a killed process.
func (p *process) Wait() (int, error) {
	p.waitOnce.Do(func() {
		err := <-p.waited

		// The command's own process has ended: whatever the teardown
		// of what it left behind does, this is its outcome.
		p.mu.Lock()
		p.stopped = p.stopping
		p.mu.Unlock()

		// The helper's report arrives before bubblewrap exits, so the
		// wait is bounded and does not hold a finished call for long.
		select {
		case <-p.statusDone:
		case <-time.After(KillGrace):
		}

		p.mu.Lock()
		switch {
		case p.status.Signal != nil:
			// A killed process has no exit code.
			p.code = -1
			p.signal = pooexec.SignalName(syscall.Signal(*p.status.Signal))
		case p.status.Exit != nil:
			p.code = *p.status.Exit
		default:
			// The helper reported nothing about the command's wait, so
			// the signal is unknown: the wrapper's own status is not the
			// command's and would name whatever took the wrapper.
			p.code = exitCode(p.cmd)
		}
		p.exited = true
		p.mu.Unlock()

		// The command has ended, so input the sandbox is still not
		// reading is not written. Finishing the input first keeps a
		// writer that nothing will read from holding the call.
		var stdinErr error
		if p.stdin != nil {
			stdinErr = p.stdin.Wait()
		}

		// A descendant may still hold a pipe open. The wait is
		// bounded, so the call cannot hang on it.
		deadline := time.After(KillGrace)
		for _, drained := range p.drains {
			select {
			case <-drained:
			case <-deadline:
				pooexec.FlushPipes(p.pipes)
				<-drained
			}
		}
		p.closePipes()

		p.mu.Lock()
		p.err = pooexec.JoinStdinIncomplete(err, stdinErr, p.stopped)
		p.mu.Unlock()
		close(p.finished)
	})

	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code, p.err
}

// Stopped reports whether the command was killed instead of exiting on
// its own.
func (p *process) Stopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped
}

// Signal returns the terminating signal name, or "" when the command did
// not die from a signal.
func (p *process) Signal() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.signal
}

// Kill stops the sandbox.
//
// The helper gets SIGTERM, and it gives the command the same graceful
// window the local executor gives: SIGTERM, then SIGKILL after the grace
// period. The helper is the sandbox's init, so the kernel ends the
// namespace when the helper exits; a descendant that left the process
// group dies with the namespace, which is the escape the local executor
// cannot close.
func (p *process) Kill() {
	p.mu.Lock()
	if p.exited {
		p.mu.Unlock()
		return
	}
	p.stopping = true
	child := p.childPID
	p.mu.Unlock()
	if child <= 0 {
		// The child may not have been read yet: a cancellation can
		// arrive as soon as the sandbox starts. Give the status stream
		// a moment, so the command gets the graceful signal too.
		select {
		case <-p.childDone:
		case <-p.done:
		case <-time.After(500 * time.Millisecond):
		}
		p.mu.Lock()
		child = p.childPID
		p.mu.Unlock()
	}
	if child <= 0 {
		// The child is not known yet: signal the whole pre-gate process
		// group. The namespace child is in it until it runs the command,
		// and a launcher killed alone would leave it stranded at the
		// startup gate.
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
		deadline := time.Now().Add(KillGrace)
		for time.Now().Before(deadline) {
			if !p.alive() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		return
	}

	// The helper forwards SIGTERM to the command and kills it after the
	// grace period. The wait is slightly longer than the grace, so the
	// helper's own escalation can finish.
	_ = syscall.Kill(child, syscall.SIGTERM)
	deadline := time.Now().Add(KillGrace + 250*time.Millisecond)
	for time.Now().Before(deadline) {
		if !p.alive() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(child, syscall.SIGKILL)
	_ = p.cmd.Process.Signal(syscall.SIGKILL)
}

// closePipes closes the ends the wait has finished with.
func (p *process) closePipes() {
	for _, pipe := range p.pipes {
		pipe.Close()
	}
	p.parentW.Close()
}

// alive reports whether the sandbox's own process is still there.
func (p *process) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// exitCode returns the command's exit code.
//
// A command that died from a signal has none, and its code is negative.
func exitCode(cmd *exec.Cmd) int {
	if cmd.ProcessState == nil {
		return -1
	}
	return cmd.ProcessState.ExitCode()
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
