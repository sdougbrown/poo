package bash_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
)

const detachUnsupportedMessage = "detach isn't supported by this workspace's executor"

// noDetachExecutor reports no detach capability while still implementing
// the detacher and service contracts, so the capability report decides.
type noDetachExecutor struct {
	started []string
}

func (*noDetachExecutor) Name() string { return "no-detach" }

func (*noDetachExecutor) Capabilities() exec.Capabilities { return exec.Capabilities{} }

func (e *noDetachExecutor) Start(_ context.Context, c exec.Command, out io.Writer) (exec.Process, error) {
	e.started = append(e.started, c.Argv[2])
	_, _ = out.Write([]byte("ran\n"))
	return stubProcess{}, nil
}

func (*noDetachExecutor) LaunchDetached(context.Context, exec.Command, exec.DetachedOptions) (exec.DetachedResult, error) {
	return exec.DetachedResult{}, errors.New("detached launch called without capability")
}

func (*noDetachExecutor) StartService(ctx context.Context, _ exec.Command, _ exec.ServiceOptions) (exec.ServiceProcess, error) {
	return &fakeService{ctx: ctx, stopped: make(chan struct{}), detached: make(chan struct{})}, nil
}

// fakeService is an in-memory service process for capability tests.
type fakeService struct {
	ctx        context.Context
	stopped    chan struct{}
	detached   chan struct{}
	stopOnce   sync.Once
	detachOnce sync.Once
	mu         sync.Mutex
	receipt    string
}

func (p *fakeService) Wait() (int, error) {
	select {
	case <-p.detached:
		return 0, exec.ErrProcessDetached
	case <-p.stopped:
		return -1, nil
	case <-p.ctx.Done():
		p.Kill()
		<-p.stopped
		return -1, nil
	}
}

func (p *fakeService) Kill() {
	p.stopOnce.Do(func() { close(p.stopped) })
}

func (p *fakeService) Stopped() bool {
	select {
	case <-p.stopped:
		return true
	default:
		return false
	}
}

func (p *fakeService) Detach(onCommit func(string) error) (string, error) {
	select {
	case <-p.stopped:
		return "", errors.New("bash: service is no longer running")
	default:
	}
	const receipt = "Detached PID 4242"
	if err := onCommit(receipt); err != nil {
		return "", err
	}
	p.mu.Lock()
	p.receipt = receipt
	p.mu.Unlock()
	p.detachOnce.Do(func() { close(p.detached) })
	return receipt, nil
}

func (p *fakeService) DetachedReceipt() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.receipt
}

// TestDetachUnsupportedRefusesRecognizedSetsidShorthand covers the
// recognized top-level setsid shorthand and its detach flags when the
// executor reports no detach capability.
func TestDetachUnsupportedRefusesRecognizedSetsidShorthand(t *testing.T) {
	tool := bash.New(bash.WithExecutor(&noDetachExecutor{}))
	envs := map[string]core.PrepareEnv{
		"local":  {WorkingDir: "/host/root"},
		"remote": {WorkingDir: "/host/root", Remote: true},
	}
	for name, env := range envs {
		for _, command := range []string{
			`setsid sleep 30 &`,
			`setsid sleep 30 < /dev/null > out.log 2>&1 &`,
		} {
			raw, err := json.Marshal(map[string]any{"command": command})
			if err != nil {
				t.Fatal(err)
			}
			if prepared, err := tool.Prepare(raw, env); err == nil || err.Error() != detachUnsupportedMessage {
				t.Errorf("%s %q: got (%v, %v), want %q", name, command, prepared, err, detachUnsupportedMessage)
			}
		}
		for _, tc := range []struct {
			background any
			include    bool
		}{
			{include: false},
			{background: true, include: true},
			{background: false, include: true},
		} {
			args := map[string]any{"command": `setsid sleep 30 &`}
			if tc.include {
				args["background"] = tc.background
			}
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			intent, err := tool.ClassifyBackground(raw)
			if err == nil || err.Error() != detachUnsupportedMessage || intent.Effective != nil {
				t.Errorf("%s background=%v/%t: classify = (%+v, %v), want %q", name, tc.background, tc.include, intent, err, detachUnsupportedMessage)
			}
		}
		scripted := env
		scripted.Scripts = scriptEnv{"launch": {Engine: core.ScriptEngineBash, Source: "setsid sleep 30 &"}}
		if _, err := tool.Prepare([]byte(`{"saved":"launch"}`), scripted); err == nil || err.Error() != detachUnsupportedMessage {
			t.Errorf("%s saved script: error = %v, want %q", name, err, detachUnsupportedMessage)
		}
	}
	// The local executor keeps permitting detach.
	if prepared, err := bash.New().Prepare([]byte(`{"command":"setsid sleep 30 &"}`), core.PrepareEnv{WorkingDir: "/host/root"}); err != nil || prepared == nil {
		t.Errorf("local executor refused setsid shorthand: (%v, %v)", prepared, err)
	}
}

// TestDetachUnsupportedRunsOrdinaryBash covers commands that are not the
// recognized top-level shorthand: they run on the normal execution path
// without a client-side refusal.
func TestDetachUnsupportedRunsOrdinaryBash(t *testing.T) {
	executor := &noDetachExecutor{}
	tool := bash.New(bash.WithExecutor(executor))
	env := core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: "/host/root", Remote: true}, Env: os.Environ()}
	commands := []string{
		`env setsid sleep 30`,
		`xargs setsid`,
		`setsid sleep 30`,
		`env setsid sleep 30 &`,
		`sh -c 'setsid sleep 30 &'`,
		`$runner setsid sleep 30 &`,
	}
	for _, command := range commands {
		raw, err := json.Marshal(map[string]any{"command": command})
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := tool.Prepare(raw, env.PrepareEnv)
		if err != nil || prepared == nil {
			t.Errorf("%q: Prepare = (%v, %v), want the ordinary path", command, prepared, err)
			continue
		}
		res, err := tool.Call(context.Background(), prepared, env)
		if err != nil || res.IsError {
			t.Errorf("%q: Call = (%+v, %v), want a normal run", command, res, err)
		}
	}
	if len(executor.started) != len(commands) {
		t.Errorf("started %d commands, want %d: %q", len(executor.started), len(commands), executor.started)
	}
	disabled := core.PrepareEnv{WorkingDir: "/host/root", Remote: true, DisableBackgroundShorthand: true}
	if prepared, err := tool.Prepare([]byte(`{"command":"setsid sleep 30 &"}`), disabled); err != nil || prepared == nil {
		t.Errorf("disabled shorthand setsid was refused: (%v, %v)", prepared, err)
	}
}

// TestDetachUnsupportedJobsDetachReturnsExactError covers an explicit jobs
// detach request on a running service under a no-detach executor.
func TestDetachUnsupportedJobsDetachReturnsExactError(t *testing.T) {
	dir := t.TempDir()
	tool := bash.New(bash.WithExecutor(&noDetachExecutor{}))
	_, sink, opts := serviceSession(t, dir, tool, `nohup sleep 30 >./srv.log 2>&1 &`, true)
	var detachResult *core.ToolResultRecord
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == core.JobsToolName && r.CallID == "c2" {
			detachResult = r
		}
	}
	if detachResult == nil || !detachResult.IsError {
		t.Fatalf("jobs detach result = %+v, want %q", detachResult, detachUnsupportedMessage)
	}
	_, text, ok := strings.Cut(detachResult.Text, "\n")
	if !ok || text != detachUnsupportedMessage {
		t.Fatalf("jobs detach text = %q, want exact %q", detachResult.Text, detachUnsupportedMessage)
	}
	for _, spec := range opts.Transport.(*pootest.Transport).Requests()[0].Tools {
		if spec.Name == core.JobsToolName {
			if strings.Contains(string(spec.Schema), "detach") {
				t.Errorf("jobs schema offers detach without executor capability: %s", spec.Schema)
			}
			return
		}
	}
	t.Fatal("jobs tool was not offered")
}

// serviceReporterExecutor reports detach capability explicitly and runs
// services through ServiceStarter, without the legacy Detacher contract.
type serviceReporterExecutor struct {
	detach bool
}

func (*serviceReporterExecutor) Name() string { return "service-reporter" }

func (e *serviceReporterExecutor) Capabilities() exec.Capabilities {
	return exec.Capabilities{Detach: e.detach}
}

func (*serviceReporterExecutor) Start(context.Context, exec.Command, io.Writer) (exec.Process, error) {
	return stubProcess{}, nil
}

func (*serviceReporterExecutor) StartService(ctx context.Context, _ exec.Command, _ exec.ServiceOptions) (exec.ServiceProcess, error) {
	return &fakeService{ctx: ctx, stopped: make(chan struct{}), detached: make(chan struct{})}, nil
}

// launchOnlyExecutor keeps detached launches without ServiceStarter.
// Ordinary commands run as a process that stays alive until it is killed
// or its context ends, so an unsupported service does not settle the run
// while the call is still open.
type launchOnlyExecutor struct {
	detachedExecutor
}

func (*launchOnlyExecutor) Start(ctx context.Context, _ exec.Command, _ io.Writer) (exec.Process, error) {
	return &fakeService{ctx: ctx, stopped: make(chan struct{}), detached: make(chan struct{})}, nil
}

// TestLaunchOnlyDetacherDoesNotAdvertiseServicePromotion pins the service
// promotion contract: a Detacher without ServiceStarter keeps immediate
// detached launches but offers neither the jobs detach action nor service
// receipt promotion.
func TestLaunchOnlyDetacherDoesNotAdvertiseServicePromotion(t *testing.T) {
	executor := &launchOnlyExecutor{}
	tool := bash.New(bash.WithExecutor(executor))
	if tool.CanDetachService() {
		t.Error("launch-only detacher advertises service detachment")
	}
	dir := t.TempDir()
	_, sink, opts := serviceSession(t, dir, tool, `nohup sleep 30 >./srv.log 2>&1 &`, false)
	var receipt string
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.CallID == "c1" {
			receipt = r.Text
		}
	}
	if !strings.Contains(receipt, "Started service j1") {
		t.Fatalf("service receipt = %q", receipt)
	}
	if strings.Contains(receipt, `jobs(action="detach"`) {
		t.Errorf("service receipt advertises detach without ServiceStarter: %q", receipt)
	}
	offered := false
	for _, spec := range opts.Transport.(*pootest.Transport).Requests()[0].Tools {
		if spec.Name == core.JobsToolName {
			offered = true
			if strings.Contains(string(spec.Schema), "detach") {
				t.Errorf("jobs schema offers detach without ServiceStarter: %s", spec.Schema)
			}
		}
	}
	if !offered {
		t.Fatal("jobs tool was not offered")
	}
	res := call(t, tool, "setsid true &", core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Env: os.Environ()})
	if res.IsError || !strings.Contains(res.Text, "Detached PID 4242") || len(executor.commands) != 1 {
		t.Fatalf("launch-only detached launch: %+v, launches=%d", res, len(executor.commands))
	}
}

// TestCapabilityReporterServiceExecutorDetaches pins the positive control:
// an executor that reports detach capability and implements ServiceStarter
// advertises and performs service detachment.
func TestCapabilityReporterServiceExecutorDetaches(t *testing.T) {
	tool := bash.New(bash.WithExecutor(&serviceReporterExecutor{detach: true}))
	if !tool.CanDetachService() {
		t.Fatal("capability-reporting service executor does not advertise detach")
	}
	dir := t.TempDir()
	_, sink, opts := serviceSession(t, dir, tool, `nohup sleep 30 >./srv.log 2>&1 &`, true)
	var startReceipt, detachText string
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok {
			switch r.CallID {
			case "c1":
				startReceipt = r.Text
			case "c2":
				detachText = r.Text
			}
		}
	}
	if !strings.Contains(startReceipt, `jobs(action="detach"`) {
		t.Errorf("service receipt omits detach promotion: %q", startReceipt)
	}
	if !strings.Contains(detachText, "Detached PID 4242") {
		t.Fatalf("jobs detach result = %q", detachText)
	}
	offered := false
	for _, spec := range opts.Transport.(*pootest.Transport).Requests()[0].Tools {
		if spec.Name == core.JobsToolName {
			offered = true
			if !strings.Contains(string(spec.Schema), `"detach"`) {
				t.Errorf("jobs schema omits detach with capable service executor: %s", spec.Schema)
			}
		}
	}
	if !offered {
		t.Fatal("jobs tool was not offered")
	}
}

// TestRemoteShadowPrepareUsesCapabilityNotRemote pins the capability report
// as the refusal rule instead of the remote marker.
func TestRemoteShadowPrepareUsesCapabilityNotRemote(t *testing.T) {
	raw := []byte(`{"command":"setsid sleep 30 &"}`)
	remote := core.PrepareEnv{WorkingDir: "/host/root", Remote: true}
	if prepared, err := bash.New().Prepare(raw, remote); err != nil || prepared == nil {
		t.Fatalf("remote shadow prepare refused setsid with local executor: (%v, %v)", prepared, err)
	}
	tool := bash.New(bash.WithExecutor(&noDetachExecutor{}))
	if _, err := tool.Prepare(raw, remote); err == nil || err.Error() != detachUnsupportedMessage {
		t.Fatalf("remote shadow prepare with no-detach executor: %v, want %q", err, detachUnsupportedMessage)
	}
}
