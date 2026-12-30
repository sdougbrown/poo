package bash_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/bash"
)

func serviceSession(t *testing.T, dir string, tool *bash.Tool, command string, detach bool) (*core.Session, *pootest.Sink, core.Options) {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"command": command})
	turns := []pootest.Turn{{Calls: []pootest.Call{{ID: "c1", Name: "bash", Arguments: raw}}}}
	if detach {
		turns = append(turns, pootest.Turn{Calls: []pootest.Call{{ID: "c2", Name: "jobs", Arguments: json.RawMessage(`{"action":"detach","job":"j1"}`)}}})
	}
	turns = append(turns, pootest.Turn{Text: "started"})
	sink := pootest.NewSink()
	opts := core.Options{Transport: pootest.NewTransport(turns...), Tools: map[string]core.Tool{"bash": tool}, ToolOrder: []string{"bash"}, Sink: sink, SessionID: "service", Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768}, WorkingDir: dir, Jobs: core.JobOptions{OnIdle: core.OnIdleHold}}
	s, err := core.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := s.Prompt(ctx, "start"); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Wait(ctx); err != nil || res.Reason != core.ReasonEndTurn {
		t.Fatalf("settle: %+v, %v", res, err)
	}
	if err := s.WaitJobs(ctx); err != nil {
		t.Fatal(err)
	}
	return s, sink, opts
}

func endedService(t *testing.T, sink *pootest.Sink) *core.JobEndedRecord {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := sink.WaitRecords(ctx, "job.ended", 1); err != nil {
		t.Fatalf("%v: %v", err, sink.Names())
	}
	for _, r := range sink.Records() {
		if end, ok := r.(*core.JobEndedRecord); ok {
			return end
		}
	}
	t.Fatal("missing job result")
	return nil
}

// detachedLeaderPID parses the PID the detach receipt names.
func detachedLeaderPID(t *testing.T, receipt string) int {
	t.Helper()
	_, rest, ok := strings.Cut(receipt, "Detached PID ")
	if !ok {
		t.Fatalf("receipt has no PID: %q", receipt)
	}
	number, _, _ := strings.Cut(rest, " ")
	return atoi(t, number)
}

func servicePID(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	return atoi(t, strings.TrimSpace(string(b)))
}

func TestNohupContainedUntilClose(t *testing.T) {
	dir := t.TempDir()
	cmd := `nohup sh -c 'echo $(cat /proc/$$/winpid 2>/dev/null || echo $$) >pid; echo ready; exec sleep 30' &`
	if runtime.GOOS == "windows" {
		// MSYS2 exec spawns a new Windows process and exits the shell, so
		// record sleep's own winpid and wait inside the shell instead.
		cmd = `nohup sh -c 'sleep 30 & echo $(cat /proc/$!/winpid) >pid; echo ready; wait' &`
	}
	s, _, _ := serviceSession(t, dir, bash.New(), cmd, false)
	waitForLog(t, filepath.Join(dir, "nohup.out"), "ready\n")
	pid := servicePID(t, dir)
	if !processAlive(pid) || len(s.JobsRunning()) != 1 {
		t.Fatal("service did not stay running after WaitJobs")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if processAlive(pid) {
		t.Fatalf("service %d survived close", pid)
	}
}

func TestServiceLeaderExitKillsSurvivors(t *testing.T) {
	dir := t.TempDir()
	_, sink, _ := serviceSession(t, dir, bash.New(), `nohup sh -c 'sleep 30 & echo $(cat /proc/$!/winpid 2>/dev/null || echo $!) >pid; exit 0' &`, false)
	end := endedService(t, sink)
	if end.Outcome != core.OutcomeOK {
		t.Fatal(end.Text)
	}
	pid := servicePID(t, dir)
	if processAlive(pid) {
		// An orphan can remain a zombie until the host's init reaps it.
		if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err != nil || !strings.Contains(string(stat), ") Z ") {
			t.Fatalf("survivor %d still running", pid)
		}
	}
}

func TestServiceCrashReportsLog(t *testing.T) {
	dir := t.TempDir()
	_, sink, _ := serviceSession(t, dir, bash.New(), `nohup sh -c 'echo failed >&2; exit 42' &`, false)
	end := endedService(t, sink)
	if !strings.Contains(end.Text, `"returncode": 42`) || !strings.Contains(end.Text, "nohup.out") {
		t.Fatalf("crash: %+v", end)
	}
	waitForLog(t, filepath.Join(dir, "nohup.out"), "failed\n")
}

func TestJobsDetachSurvivesCloseAndRestore(t *testing.T) {
	dir := t.TempDir()
	var leaderPID int
	childPIDFile := filepath.Join(dir, "child.pid")
	t.Cleanup(func() {
		killEscaped(t, childPIDFile)
		killEscaped(t, filepath.Join(dir, "pid"))
		if leaderPID > 0 {
			if p, err := os.FindProcess(leaderPID); err == nil {
				_ = p.Kill()
			}
			deadline := time.Now().Add(2 * time.Second)
			for processAlive(leaderPID) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
		}
	})
	cmd := `nohup sh -c 'echo $(cat /proc/$$/winpid 2>/dev/null || echo $$) >pid; echo ready; while ! test -e resume; do sleep .01; done; echo after; echo close >&2; exec sleep 30' &`
	if runtime.GOOS == "windows" {
		cmd = `nohup sh -c 'echo $(cat /proc/$$/winpid) >pid; echo ready; while ! test -e resume; do sleep .01; done; echo after; echo close >&2; bash -c "echo \$(cat /proc/\$\$/winpid) >child.pid; while (( SECONDS < 30 )); do sleep .05; done" & wait' &`
	}
	s, sink, opts := serviceSession(t, dir, bash.New(), cmd, true)
	waitForLog(t, filepath.Join(dir, "nohup.out"), "ready\n")
	pid := servicePID(t, dir)
	end := endedService(t, sink)
	if end.Cause != core.CauseDetached {
		t.Fatalf("job: %+v", end)
	}
	var receipt string
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == "jobs" {
			receipt = r.Text
		}
	}
	if runtime.GOOS == "windows" {
		leaderPID = detachedLeaderPID(t, receipt)
		if !strings.Contains(receipt, "(log: nohup.out)") || !processAlive(leaderPID) || !processAlive(pid) {
			t.Fatalf("receipt: %q (leader %d, service %d)", receipt, leaderPID, pid)
		}
	} else if !strings.Contains(receipt, fmt.Sprintf("Detached PID %d (log: nohup.out)", pid)) {
		t.Fatalf("receipt: %q", receipt)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "resume"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitForLog(t, filepath.Join(dir, "nohup.out"), "ready\nafter\nclose\n")
	if runtime.GOOS == "windows" {
		deadline := time.Now().Add(2 * time.Second)
		for {
			raw, err := os.ReadFile(childPIDFile)
			next, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err == nil && parseErr == nil && strings.HasSuffix(string(raw), "\n") && next > 0 && next != pid && processAlive(next) {
				pid = next
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no live child PID in %s: read %q (%v)", childPIDFile, raw, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	opts.Sink = pootest.NewSink()
	header := &core.SessionCreatedRecord{RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion, SessionID: opts.SessionID, WorkingDir: dir}}
	for _, spec := range opts.Transport.(*pootest.Transport).Requests()[0].Tools {
		header.Tools = append(header.Tools, core.ToolInfo{Name: spec.Name, Class: spec.Class, Background: spec.Background})
	}
	restored, _, err := core.Restore(opts, append([]core.Record{header}, sink.Records()...))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if len(restored.Jobs()) != 0 || len(restored.HeldJobs()) != 0 || !processAlive(pid) {
		t.Fatal("restore redelivered or stopped the detached service")
	}
}

func TestBwrapNohupRunsAsContainedService(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux namespaces required")
	}
	executor, err := bwrap.New(bwrap.Options{})
	if err != nil {
		t.Fatal(err)
	}
	host, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		t.Fatal(err)
	}
	for _, stop := range []string{"cancel", "close"} {
		t.Run(stop, func(t *testing.T) {
			dir := t.TempDir()
			s, sink, opts := serviceSession(t, dir, bash.New(bash.WithExecutor(executor)), `nohup sh -c 'exec 3>lock; flock -x 3 || exit 1; readlink /proc/self/ns/pid >ns; echo ready >ready; exec sleep 30' &`, false)
			found := false
			for _, spec := range opts.Transport.(*pootest.Transport).Requests()[0].Tools {
				if spec.Name == "jobs" {
					found = true
					if strings.Contains(string(spec.Schema), "detach") || spec.Class != core.ClassReadOnly {
						t.Fatalf("unexpected jobs spec: %+v", spec)
					}
				}
			}
			if !found {
				t.Fatal("jobs not offered")
			}
			waitForLog(t, filepath.Join(dir, "ready"), "ready\n")
			ns, err := os.ReadFile(filepath.Join(dir, "ns"))
			if err != nil || !strings.HasPrefix(string(ns), "pid:[") || strings.TrimSpace(string(ns)) == host {
				t.Fatalf("not in sandbox: %q (%v)", ns, err)
			}
			lock, err := os.Open(filepath.Join(dir, "lock"))
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			check := func() error { return lockFileNonBlocking(lock) }
			if err := check(); !isWouldBlock(err) {
				t.Fatalf("service not holding lock: %v", err)
			}
			if stop == "cancel" {
				if err := s.CancelJob("j1"); err != nil {
					t.Fatal(err)
				}
				endedService(t, sink)
			} else if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if err := check(); err != nil {
				t.Fatalf("service survived %s: %v", stop, err)
			}
		})
	}
}

func TestLocalLaunchRejectsEmptyArgv(t *testing.T) {
	local := bash.NewLocal()
	t.Run("service", func(t *testing.T) {
		if _, err := local.StartService(t.Context(), exec.Command{}, exec.ServiceOptions{}); err == nil {
			t.Fatal("started a service without a command")
		}
	})
	for _, foreground := range []bool{false, true} {
		t.Run(fmt.Sprintf("detached/foreground=%t", foreground), func(t *testing.T) {
			if _, err := local.LaunchDetached(t.Context(), exec.Command{}, exec.DetachedOptions{Foreground: foreground}); err == nil {
				t.Fatal("detached without a command")
			}
		})
	}
}

func TestServiceDetachAfterExit(t *testing.T) {
	proc, err := bash.NewLocal().StartService(t.Context(), exec.Command{Argv: []string{exec.BashPath(), "-c", "true"}}, exec.ServiceOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if code, err := proc.Wait(); code != 0 || err != nil {
		t.Fatalf("exit: %d, %v", code, err)
	}
	if receipt, err := proc.Detach(func(string) error {
		t.Error("committed after exit")
		return nil
	}); receipt != "" || err == nil || proc.DetachedReceipt() != "" {
		t.Fatalf("detach after exit: %q, %v", receipt, err)
	}
}

func TestServiceRace(t *testing.T) {
	for i := range 32 {
		ctx, cancel := context.WithCancel(t.Context())
		proc, err := bash.NewLocal().StartService(ctx, exec.Command{Argv: []string{exec.BashPath(), "-c", "true"}}, exec.ServiceOptions{})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		done := make(chan struct{})
		if i%2 == 0 {
			cancel()
		}
		go func() { defer close(done); cancel(); proc.Kill() }()
		committed := false
		receipt, err := proc.Detach(func(string) error { committed = true; return nil })
		code, waitErr := proc.Wait()
		<-done
		if committed != (err == nil) || committed != errors.Is(waitErr, exec.ErrProcessDetached) || committed && (i%2 == 0 || receipt == "" || code != 0 || proc.Stopped()) || receipt != proc.DetachedReceipt() {
			t.Fatalf("winner mismatch: %q, %v, %d, %v", receipt, err, code, waitErr)
		}
	}
}

func TestServiceFailedCommitKeepsContainment(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	proc, err := bash.NewLocal().StartService(ctx, exec.Command{Argv: []string{exec.BashPath(), "-c", "sleep 30"}}, exec.ServiceOptions{})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := proc.Detach(func(string) error { cancel(); return context.Canceled })
	if receipt != "" || !errors.Is(err, context.Canceled) || proc.DetachedReceipt() != "" {
		t.Fatalf("failed commit: %q,%v", receipt, err)
	}
	if _, err := proc.Wait(); errors.Is(err, exec.ErrProcessDetached) || !proc.Stopped() {
		t.Fatalf("service escaped: %v", err)
	}
}

type nestedServiceCaller struct{ *pootest.JobTool }

func (nestedServiceCaller) Call(ctx context.Context, _ core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	results, err := env.Nested.Call(ctx, []core.NestedCall{{Tool: "bash", Arguments: []byte(`{"command":"nohup true &"}`)}})
	if err != nil {
		return core.ToolResult{}, err
	}
	return core.ToolResult{Text: results[0].Text}, nil
}

func TestServiceRefusalsBeforeAsk(t *testing.T) {
	policy, err := perm.New(perm.Options{Rules: []perm.Rule{{Tool: "outer", Action: perm.ActionAllow}}, Fallback: perm.ActionDeny})
	if err != nil {
		t.Fatal(err)
	}
	sink := pootest.NewSink()
	tr := pootest.NewTransport(pootest.Turn{Calls: []pootest.Call{{ID: "nested", Name: "outer", Arguments: []byte(`{}`)}, {ID: "input", Name: "bash", Arguments: []byte(`{"command":"nohup true &","input":"data"}`)}}}, pootest.Turn{Text: "done"})
	s, err := core.New(core.Options{Transport: tr, Tools: map[string]core.Tool{"bash": bash.New(), "outer": nestedServiceCaller{pootest.NewJobTool("outer", core.BackgroundNever)}}, ToolOrder: []string{"outer", "bash"}, Sink: sink, Policy: policy, WorkingDir: t.TempDir(), SessionID: "refuse", Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Prompt(t.Context(), "start"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	var results string
	for _, rec := range sink.Records() {
		switch r := rec.(type) {
		case *core.PermissionAskedRecord:
			t.Fatalf("asked about invalid input: %+v", r)
		case *core.ToolResultRecord:
			results += r.Text
		}
	}
	if !strings.Contains(results, "top-level") || !strings.Contains(results, "stdin input") {
		t.Fatalf("missing refusal: %q", results)
	}
}

func TestNohupClassificationAndDirectRefusals(t *testing.T) {
	tool := bash.New()
	for _, key := range []string{"cmd", "script", "command"} {
		intent, err := tool.ClassifyBackground([]byte(fmt.Sprintf(`{"%s":"nohup true &"}`, key)))
		if err != nil || !intent.Service || string(intent.Effective) != `{"command":"nohup true"}` {
			t.Fatalf("%s: %+v %v", key, intent, err)
		}
	}
	for _, raw := range []string{`{"command":"nohup true &","input":""}`, `{"command":"nohup true &","background":false}`} {
		if _, err := tool.ClassifyBackground([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	env := core.PrepareEnv{Scripts: scriptEnv{"svc": {Engine: core.ScriptEngineBash, Source: "nohup true &"}}}
	for _, raw := range []string{`{"command":"nohup true &"}`, `{"saved":"svc"}`} {
		prep, err := tool.Prepare([]byte(raw), env)
		if err == nil || !strings.Contains(err.Error(), "top-level") {
			t.Fatalf("%s: %v", raw, err)
		}
		if _, err := tool.Call(t.Context(), prep, core.ToolEnv{}); err == nil {
			t.Fatal("ran unprepared service")
		}
	}
}

func TestServiceTrailingCommentKeepsStderrMerge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command string
		logFile string
	}{
		{"default_log", "nohup sh -c 'echo boom-stderr >&2; exit 1' & # dev server", "nohup.out"},
		{"explicit_stdout_log", "nohup sh -c 'echo boom-stderr >&2; exit 1' >svc.log & # dev server", "svc.log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tool := bash.New()
			intent, err := tool.ClassifyBackground([]byte(fmt.Sprintf(`{"command":%q}`, tc.command)))
			if err != nil || !intent.Service {
				t.Fatalf("classify %q: %+v %v", tc.command, intent, err)
			}
			prep, err := tool.Prepare(intent.Effective, core.PrepareEnv{WorkingDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			res, err := tool.Call(t.Context(), prep, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Service: true})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(res.Text, `"returncode": 1`) {
				t.Fatalf("expected non-zero exit observation, got: %q", res.Text)
			}
			data, err := os.ReadFile(filepath.Join(dir, tc.logFile))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "boom-stderr") {
				t.Fatalf("expected stderr merged into %s, got %q", tc.logFile, string(data))
			}
		})
	}
}
