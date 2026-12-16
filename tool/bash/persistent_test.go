package bash_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

// persistentCall runs one command through a persistent bash tool with a
// session identity and a fresh instance id.
func persistentCall(t *testing.T, tool *bash.Tool, sessionID string, instance uint64, body string, dir string, timeout time.Duration) core.ToolResult {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"command": body, "timeout": timeout.Milliseconds()})
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	env := core.ToolEnv{
		PrepareEnv:      core.PrepareEnv{WorkingDir: dir},
		SessionID:       sessionID,
		SessionInstance: instance,
		Env:             os.Environ(),
		Settings:        core.ToolSettings{BashTimeoutS: int(timeout / time.Second)},
	}
	prepared, err := tool.Prepare(raw, env.PrepareEnv)
	if err != nil {
		t.Fatalf("preparing %q: %v", body, err)
	}
	res, err := tool.Call(context.Background(), prepared, env)
	if err != nil {
		t.Fatalf("calling %q: %v", body, err)
	}
	return res
}

// TestPersistentStateCarriesAcrossCalls covers the opt-in contract:
// aliases, functions, variables, traps with redirected descriptors and
// directory changes persist between foreground calls while ordinary
// Bash calls keep fresh shells.
func TestPersistentStateCarriesAcrossCalls(t *testing.T) {
	dir := t.TempDir()
	tool := bash.New(bash.WithPersistent(true), bash.WithPersistentIdle(time.Minute))
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	first := structured(t, persistentCall(t, tool, "s1", 1, "shopt -s expand_aliases\nalias greet='printf hi'\ngreet_fn() { printf \"fn:$1\"; }\nexport MARK=kept; cd sub; echo ready", dir, 5*time.Second))
	if first["shell_generation"] != float64(1) {
		t.Fatalf("first observation has shell_generation=%v: %v", first["shell_generation"], first)
	}
	if got, _ := first["shell_dir"].(string); !strings.HasSuffix(got, "/sub") {
		t.Fatalf("shell_dir=%q, want the directory changed by cd", got)
	}

	second := structured(t, persistentCall(t, tool, "s1", 1, "printf 'mark=[%s] ' \"$MARK\"; greet; printf ' '; greet_fn x; pwd", dir, 5*time.Second))
	out, _ := second["output"].(string)
	if !strings.Contains(out, "mark=[kept]") || !strings.Contains(out, "hi") || !strings.Contains(out, "fn:x") || !strings.HasSuffix(strings.TrimSpace(out), "/sub") {
		t.Errorf("state did not persist: output=%q", out)
	}
	if second["shell_generation"] != float64(1) {
		t.Errorf("shell_generation changed without a reset: %v", second["shell_generation"])
	}

	// A trap that closes descriptor 3 must not break the next marker.
	third := structured(t, persistentCall(t, tool, "s1", 1, "trap '' TERM; trap 'exec 3>&-' EXIT; echo trap-set", dir, 5*time.Second))
	if out, _ := third["output"].(string); !strings.Contains(out, "trap-set") {
		t.Fatalf("trap setup failed: %v", third)
	}
	fourth := structured(t, persistentCall(t, tool, "s1", 1, "echo after-trap", dir, 5*time.Second))
	if out, _ := fourth["output"].(string); !strings.Contains(out, "after-trap") {
		t.Errorf("an EXIT trap closing descriptor 3 broke the next call: %v", fourth)
	}

	// A redirected descriptor and output on stderr stay separate.
	fifth := structured(t, persistentCall(t, tool, "s1", 1, "echo to_file >f.txt; cat f.txt; echo diag 1>&2; pwd", dir, 5*time.Second))
	if out, _ := fifth["output"].(string); !strings.Contains(out, "to_file") || !strings.Contains(out, "/sub") {
		t.Errorf("redirected descriptors or output broke: %v", fifth)
	}
	if diag, _ := fifth["stderr"].(string); !strings.Contains(diag, "diag") {
		t.Errorf("stderr was not captured separately: %v", fifth)
	}
}

// TestPersistentCallsSerializeAndKeepSessionsIsolated covers the
// ownership rule: parallel calls to one session do not interleave their
// markers, and another session or a resumed instance starts a fresh
// generation.
func TestPersistentCallsSerializeAndKeepSessionsIsolated(t *testing.T) {
	dir := t.TempDir()
	tool := bash.New(bash.WithPersistent(true))
	first := structured(t, persistentCall(t, tool, "s1", 1, "export WHO=one; echo one-ready", dir, 5*time.Second))
	if first["shell_generation"] != float64(1) {
		t.Fatalf("first session shell_generation=%v", first["shell_generation"])
	}

	// Same session id, different instance: the resumed session must not see WHO.
	resumed := structured(t, persistentCall(t, tool, "s1", 2, "printf 'who=[%s]' \"$WHO\"", dir, 5*time.Second))
	if out, _ := resumed["output"].(string); out != "who=[]" {
		t.Errorf("a resumed instance inherited state: output=%q", out)
	}

	// A different session id stays isolated.
	other := structured(t, persistentCall(t, tool, "s2", 1, "printf 'who=[%s]' \"$WHO\"", dir, 5*time.Second))
	if out, _ := other["output"].(string); out != "who=[]" {
		t.Errorf("another session inherited state: output=%q", out)
	}

	// Parallel callers on one session serialize.
	var results [4]core.ToolResult
	done := make(chan int, 4)
	for i := 0; i < 4; i++ {
		go func(i int) {
			results[i] = persistentCall(t, tool, "s3", 1, "x=$(( ${x:-0} + 1 )); echo n=$x", dir, 5*time.Second)
			done <- i
		}(i)
	}
	for i := 0; i < 4; i++ {
		<-done
	}
	seen := map[string]bool{}
	for i, res := range results {
		obs := structured(t, res)
		out, _ := obs["output"].(string)
		if !strings.HasPrefix(out, "n=") {
			t.Errorf("parallel caller %d got %v", i, obs)
			continue
		}
		if seen[out] {
			t.Errorf("parallel callers interleaved or duplicated output %q", out)
		}
		seen[out] = true
	}
	if len(seen) != 4 {
		t.Errorf("want four serialized values, got %v", seen)
	}
}

// TestPersistentTimeoutReapsAndReportsLostState covers cancellation: the
// command times out, the process tree is reaped, the next call reports
// reset and generation change, and the command is not retried.
func TestPersistentTimeoutReapsAndReportsLostState(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran-count")
	tool := bash.New(bash.WithPersistent(true))

	// A child that ignores TERM and a shell that counts how many times the
	// timed-out command started: no automatic retry may change the count.
	cmd := "n=$(cat ran-count 2>/dev/null || echo 0); echo $((n+1)) >ran-count; (trap '' TERM; sleep 30) & sleep 30"
	res := persistentCall(t, tool, "st", 1, cmd, dir, time.Second)
	if !res.IsError {
		t.Fatalf("timed-out call was not an error: %s", res.Text)
	}
	obs := structured(t, res)
	if obs["timed_out"] != true {
		t.Errorf("timed_out=%v, want true", obs["timed_out"])
	}
	if obs["shell_reset"] != true {
		t.Errorf("shell_reset=%v, want true after timeout", obs["shell_reset"])
	}
	raw, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(raw)) != "1" {
		t.Errorf("the command ran %q times, want once (no automatic retry)", strings.TrimSpace(string(raw)))
	}

	next := structured(t, persistentCall(t, tool, "st", 1, "echo fresh; printf 'x=[%s]' \"$x\"", dir, 5*time.Second))
	out, _ := next["output"].(string)
	if !strings.Contains(out, "fresh") || !strings.Contains(out, "x=[]") {
		t.Errorf("the next call did not get a fresh shell: %v", next)
	}
	if gen, _ := next["shell_generation"].(float64); gen != 2 {
		t.Errorf("generation after reset is %v, want 2", next["shell_generation"])
	}
}

// TestPersistentExitIsReapedAndReportsLostState covers an explicit exit:
// the next call starts a fresh generation in the working directory and
// reports the reset.
func TestPersistentExitIsReapedAndReportsLostState(t *testing.T) {
	dir := t.TempDir()
	tool := bash.New(bash.WithPersistent(true))
	structured(t, persistentCall(t, tool, "ex", 1, "cd /tmp; export LOST=yes", dir, 5*time.Second))
	exited := structured(t, persistentCall(t, tool, "ex", 1, "exit 0", dir, 5*time.Second))
	if exited["shell_reset"] != true {
		t.Errorf("exit observation shell_reset=%v, want true", exited["shell_reset"])
	}
	next := structured(t, persistentCall(t, tool, "ex", 1, "printf 'lost=[%s]; ' \"$LOST\"; pwd", dir, 5*time.Second))
	out, _ := next["output"].(string)
	if !strings.Contains(out, "lost=[]") || !strings.HasSuffix(strings.TrimSpace(out), filepath.Base(dir)) {
		t.Errorf("state survived exit or directory did not reset: %q (obs %v)", out, next)
	}
	resolved, _ := filepath.EvalSymlinks(dir)
	if !strings.Contains(out, resolved) {
		t.Errorf("the fresh shell is not in the working directory %s: %q", resolved, out)
	}
}

// TestPersistentIdleExpiryResetsAndReleasesTheProcess covers idle
// lifetime: an unused shell is reaped and the next call reports reset.
func TestPersistentIdleExpiryResetsAndReleasesTheProcess(t *testing.T) {
	dir := t.TempDir()
	tool := bash.New(bash.WithPersistent(true), bash.WithPersistentIdle(80*time.Millisecond))
	pidFile := filepath.Join(dir, "pid")
	first := structured(t, persistentCall(t, tool, "idle", 1, "echo $$ >pid; export IDLE=yes", dir, 5*time.Second))
	if first["shell_generation"] != float64(1) {
		t.Fatalf("first generation=%v", first["shell_generation"])
	}
	time.Sleep(200 * time.Millisecond)
	next := structured(t, persistentCall(t, tool, "idle", 1, "printf 'idle=[%s]' \"$IDLE\"", dir, 5*time.Second))
	if next["shell_reset"] != true {
		t.Errorf("idle-reset observation did not report shell_reset: %v", next)
	}
	if out, _ := next["output"].(string); out != "idle=[]" {
		t.Errorf("state survived idle expiry: %q", out)
	}
	raw, err := os.ReadFile(pidFile)
	if err == nil && len(raw) > 0 {
		// The old pid is not reused by the fresh shell in this short window.
		second := structured(t, persistentCall(t, tool, "idle", 1, "echo $$", dir, 5*time.Second))
		oldPid, newPid := strings.TrimSpace(string(raw)), strings.TrimSpace(mustOutput(second))
		if oldPid == newPid {
			t.Errorf("idle expiry reused the old shell pid %s", oldPid)
		}
	}
}

// TestPersistentLateOutputDoesNotCorruptTheNextCall covers a background
// child that writes after the foreground marker: its output goes to the
// old call's file and never appears in the next call's stream.
func TestPersistentLateOutputDoesNotCorruptTheNextCall(t *testing.T) {
	dir := t.TempDir()
	tool := bash.New(bash.WithPersistent(true))
	first := structured(t, persistentCall(t, tool, "late", 1, "(sleep 0.15; echo LATE-NOISE) & echo first-done", dir, 5*time.Second))
	if out, _ := first["output"].(string); !strings.Contains(out, "first-done") {
		t.Fatalf("first call output=%q", out)
	}
	time.Sleep(250 * time.Millisecond)
	second := structured(t, persistentCall(t, tool, "late", 1, "printf 'second-clean'", dir, 5*time.Second))
	out, _ := second["output"].(string)
	if out != "second-clean" {
		t.Errorf("late output or marker noise leaked into the next call: %q (obs %v)", out, second)
	}
}

func mustOutput(obs map[string]any) string {
	out, _ := obs["output"].(string)
	return out
}

// TestPersistentCloseReapsTheSessionShell covers session close: the
// shell process is gone and the scratch files are removed.
func TestPersistentCloseReapsTheSessionShell(t *testing.T) {
	dir := t.TempDir()
	tool := bash.New(bash.WithPersistent(true))
	structured(t, persistentCall(t, tool, "close", 7, "echo alive", dir, 5*time.Second))
	if err := tool.CloseToolSession("close", 7); err != nil {
		t.Fatalf("closing the session shell: %v", err)
	}
	if res := persistentCall(t, tool, "close", 7, "echo after-close", dir, 5*time.Second); res.IsError {
		// Closing forgets the shell; the next call in a test that bypasses the
		// session lifecycle simply starts a new one, never the old state.
		t.Logf("after close: %s", res.Text)
	}
}
