package wake_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/tool/wake"
)

// The wake tool's file watch: an existing match, a match after a poll, a
// deadline without one, and the argument's boundaries.

// neverTimer is a timer that never fires.
func neverTimer(time.Duration) <-chan time.Time {
	return make(chan time.Time)
}

// prepareWatch validates one call in an environment.
func prepareWatch(t *testing.T, tool *wake.Tool, raw string, env poo.PrepareEnv) poo.Prepared {
	t.Helper()
	p, err := tool.Prepare(json.RawMessage(raw), env)
	if err != nil {
		t.Fatalf("preparing %s: %v", raw, err)
	}
	return p
}

// writeLog writes a file in dir and returns its path.
func writeLog(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "app.log")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing the log: %v", err)
	}
	return path
}

// TestWatchFiresOnAnExistingMatchAtArm covers the arm scan: a pattern
// already in the file fires at once and says so.
func TestWatchFiresOnAnExistingMatchAtArm(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "start\nERROR boom\nend\n")
	env := poo.PrepareEnv{WorkingDir: dir}
	tool := wake.New()
	p := prepareWatch(t, tool, `{"path":"app.log","pattern":"ERROR","context":1}`, env)

	res, err := tool.Call(context.Background(), p, poo.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	for _, want := range []string{
		"already present when armed",
		"ERROR boom",
		"start",
		"end",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("the payload %q does not contain %q", res.Text, want)
		}
	}
	if res.IsError {
		t.Error("an existing match is marked an error")
	}
}

// TestWatchFiresAfterAPollMatches covers the poll path: only the new
// bytes are matched, and the payload carries the match with its context.
func TestWatchFiresAfterAPollMatches(t *testing.T) {
	dir := t.TempDir()
	logPath := writeLog(t, dir, "start\n")
	env := poo.PrepareEnv{WorkingDir: dir}

	ticks := make(chan time.Time, 1)
	polled := make(chan struct{}, 1)
	var once sync.Once
	tool := wake.New(
		wake.WithTimer(neverTimer),
		wake.WithPoll(func(time.Duration) <-chan time.Time {
			once.Do(func() { polled <- struct{}{} })
			return ticks
		}),
	)
	p := prepareWatch(t, tool, `{"path":"app.log","pattern":"ERROR","context":1,"tail_lines":5}`, env)

	type callResult struct {
		res poo.ToolResult
		err error
	}
	done := make(chan callResult, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		res, err := tool.Call(ctx, p, poo.ToolEnv{PrepareEnv: env})
		done <- callResult{res: res, err: err}
	}()

	select {
	case <-polled:
	case <-ctx.Done():
		t.Fatal("the watch never polled")
	}
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("opening the log: %v", err)
	}
	if _, err := f.WriteString("ok\nERROR disk full\nnext\n"); err != nil {
		t.Fatalf("appending to the log: %v", err)
	}
	f.Close()
	ticks <- time.Now()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("calling the wake: %v", got.err)
		}
		for _, want := range []string{"the pattern matched", "ok\nERROR disk full\nnext"} {
			if !strings.Contains(got.res.Text, want) {
				t.Errorf("the payload %q does not contain %q", got.res.Text, want)
			}
		}
	case <-ctx.Done():
		t.Fatal("the watch did not fire after the poll")
	}
}

// TestWatchPollFindsAMatchInTheRecentWindow covers the bounded poll: a
// file that grew past the read window is scanned over its recent tail,
// and a match there still fires.
func TestWatchPollFindsAMatchInTheRecentWindow(t *testing.T) {
	dir := t.TempDir()
	logPath := writeLog(t, dir, "start\n")
	env := poo.PrepareEnv{WorkingDir: dir}

	ticks := make(chan time.Time, 1)
	polled := make(chan struct{}, 1)
	var once sync.Once
	tool := wake.New(
		wake.WithTimer(neverTimer),
		wake.WithPoll(func(time.Duration) <-chan time.Time {
			once.Do(func() { polled <- struct{}{} })
			return ticks
		}),
	)
	p := prepareWatch(t, tool, `{"path":"app.log","pattern":"ERROR","context":0,"tail_lines":2}`, env)

	type callResult struct {
		res poo.ToolResult
		err error
	}
	done := make(chan callResult, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		res, err := tool.Call(ctx, p, poo.ToolEnv{PrepareEnv: env})
		done <- callResult{res: res, err: err}
	}()

	select {
	case <-polled:
	case <-ctx.Done():
		t.Fatal("the watch never polled")
	}
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("opening the log: %v", err)
	}
	// Grow the file well past 2 * tailScanBytes before the match, so
	// only the recent window can find it.
	if _, err := f.WriteString(strings.Repeat("filler line\n", 20000) + "ERROR recent\n"); err != nil {
		t.Fatalf("growing the log: %v", err)
	}
	f.Close()
	ticks <- time.Now()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("calling the wake: %v", got.err)
		}
		if !strings.Contains(got.res.Text, "ERROR recent") {
			t.Errorf("the recent-window match did not fire: %q", got.res.Text)
		}
	case <-ctx.Done():
		t.Fatal("the watch did not fire on the recent-window match")
	}
}

// TestWatchWaitsForAMissingFileToAppear covers the missing-file path: a
// watch on a path that does not exist stays pending, then fires when the
// file appears with a match.
func TestWatchWaitsForAMissingFileToAppear(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	env := poo.PrepareEnv{WorkingDir: dir}

	ticks := make(chan time.Time, 1)
	polled := make(chan int, 2)
	var mu sync.Mutex
	calls := 0
	tool := wake.New(
		wake.WithTimer(neverTimer),
		wake.WithPoll(func(time.Duration) <-chan time.Time {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			select {
			case polled <- n:
			default:
			}
			return ticks
		}),
	)
	p := prepareWatch(t, tool, `{"path":"app.log","pattern":"READY"}`, env)

	type callResult struct {
		res poo.ToolResult
		err error
	}
	done := make(chan callResult, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		res, err := tool.Call(ctx, p, poo.ToolEnv{PrepareEnv: env})
		done <- callResult{res: res, err: err}
	}()

	select {
	case <-polled:
	case <-ctx.Done():
		t.Fatal("the watch never polled")
	}
	// A poll while the file is missing must not fire; the second poll
	// call proves the first tick was processed and the call is pending.
	ticks <- time.Now()
	select {
	case n := <-polled:
		if n < 2 {
			t.Fatalf("the poll count is %d, want at least 2", n)
		}
	case <-ctx.Done():
		t.Fatal("the watch did not stay pending on the missing file")
	}
	select {
	case got := <-done:
		t.Fatalf("the watch fired before the file appeared: %+v", got)
	default:
	}

	if err := os.WriteFile(path, []byte("first\nREADY now\nlast\n"), 0o644); err != nil {
		t.Fatalf("creating the watched file: %v", err)
	}
	ticks <- time.Now()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("calling the wake: %v", got.err)
		}
		if got.res.IsError {
			t.Errorf("the match is marked an error: %q", got.res.Text)
		}
		if !strings.Contains(got.res.Text, "READY now") {
			t.Errorf("the payload %q does not carry the file's match", got.res.Text)
		}
	case <-ctx.Done():
		t.Fatal("the watch did not fire when the file appeared")
	}
}

// TestWatchDeadlineWithoutAMatchReturnsTheTail covers the timer side of
// a wake that also watches: no match before the deadline returns the
// tail and says there was no match.
func TestWatchDeadlineWithoutAMatchReturnsTheTail(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "one\ntwo\nthree\n")
	env := poo.PrepareEnv{WorkingDir: dir}
	tool := wake.New(wake.WithTimer(immediate), wake.WithPoll(neverTimer))
	p := prepareWatch(t, tool, `{"path":"app.log","pattern":"ERROR","after_s":1,"tail_lines":2}`, env)

	res, err := tool.Call(context.Background(), p, poo.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	for _, want := range []string{"no match after 1s", "two", "three"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("the payload %q does not contain %q", res.Text, want)
		}
	}
	if strings.Contains(res.Text, "one") {
		t.Errorf("the payload carries more than the last two lines: %q", res.Text)
	}
}

// TestWatchOnlyDeadlineIsBelowTheJobTimeout covers the watch with no
// timer: its deadline is the job-timeout cap.
func TestWatchOnlyDeadlineIsBelowTheJobTimeout(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "one\n")
	env := poo.PrepareEnv{WorkingDir: dir}
	var waited time.Duration
	tool := wake.New(
		wake.WithTimer(func(d time.Duration) <-chan time.Time {
			waited = d
			return immediate(d)
		}),
		wake.WithPoll(neverTimer),
	)
	p := prepareWatch(t, tool, `{"path":"app.log","pattern":"ERROR"}`, env)

	if _, err := tool.Call(context.Background(), p, poo.ToolEnv{
		PrepareEnv: env,
		JobTimeout: 10 * time.Second,
	}); err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if waited != 9*time.Second {
		t.Errorf("the watch deadline is %s, want 9s", waited)
	}
}

// TestWatchRefusesHalfAPair covers the pairing rule: path and pattern
// are given together or not at all.
func TestWatchRefusesHalfAPair(t *testing.T) {
	dir := t.TempDir()
	env := poo.PrepareEnv{WorkingDir: dir}
	tool := wake.New()
	for _, raw := range []string{
		`{}`,
		`{"path":"app.log"}`,
		`{"pattern":"ERROR"}`,
		`{"after_s":1,"path":"app.log"}`,
		`{"after_s":1,"pattern":"ERROR"}`,
	} {
		if _, err := tool.Prepare(json.RawMessage(raw), env); err == nil {
			t.Errorf("preparing %s succeeded, want a refusal", raw)
		}
	}
}

// TestWatchRefusesABadRegexp covers the pattern's syntax.
func TestWatchRefusesABadRegexp(t *testing.T) {
	dir := t.TempDir()
	env := poo.PrepareEnv{WorkingDir: dir}
	if _, err := wake.New().Prepare(json.RawMessage(`{"path":"app.log","pattern":"("}`), env); err == nil {
		t.Fatal("a malformed regular expression was accepted")
	}
}

// TestWatchRefusesAProtectedPath covers the protected-path check.
func TestWatchRefusesAProtectedPath(t *testing.T) {
	dir := t.TempDir()
	env := poo.PrepareEnv{
		WorkingDir:     dir,
		ProtectedPaths: []string{filepath.Join(dir, "secret.log")},
	}
	if _, err := wake.New().Prepare(json.RawMessage(`{"path":"secret.log","pattern":"x"}`), env); err == nil {
		t.Fatal("a protected path was accepted")
	}
}

// TestWatchRefusesAnOutsidePathWhenReadsAreRestricted covers the read
// restriction.
func TestWatchRefusesAnOutsidePathWhenReadsAreRestricted(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "other.log")
	raw, err := json.Marshal(map[string]any{"path": outside, "pattern": "x"})
	if err != nil {
		t.Fatal(err)
	}
	env := poo.PrepareEnv{WorkingDir: dir, RestrictRead: true}
	if _, err := wake.New().Prepare(raw, env); err == nil {
		t.Fatal("a path outside the working directory was accepted")
	}
}

// TestWatchRunsThenOnAMatch covers the command: a match runs `then` and
// returns its output instead of the match payload.
func TestWatchRunsThenOnAMatch(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, dir, "ERROR boom\n")
	env := poo.PrepareEnv{WorkingDir: dir}
	executor := &fakeExecutor{output: "then ran\n"}
	tool := wake.New(wake.WithExecutor(executor))
	p := prepareWatch(t, tool, `{"path":"app.log","pattern":"ERROR","then":"printf watched"}`, env)

	res, err := tool.Call(context.Background(), p, poo.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if !strings.Contains(res.Text, "then ran") {
		t.Errorf("the result is %q, want the command's output", res.Text)
	}
	if strings.Contains(res.Text, "already present when armed") {
		t.Errorf("the result carries the match payload too: %q", res.Text)
	}
	wantArgv := []string{"/bin/bash", "-c", "printf watched"}
	if got := executor.command().Argv; strings.Join(got, " ") != strings.Join(wantArgv, " ") {
		t.Errorf("the command is %v, want %v", got, wantArgv)
	}
}

// TestWatchRefusesAnOverflowingEveryS covers the upper bound on the poll
// cadence: a value past the duration range is refused, not turned into a
// negative interval.
func TestWatchRefusesAnOverflowingEveryS(t *testing.T) {
	dir := t.TempDir()
	env := poo.PrepareEnv{WorkingDir: dir}
	raw := `{"path":"app.log","pattern":"x","every_s":10000000000}`
	if _, err := wake.New().Prepare(json.RawMessage(raw), env); err == nil {
		t.Fatal("an overflowing every_s was accepted")
	}
}

// TestWatchRefusesAReplacedPathOnPoll covers the identity check: a file
// swapped for a symlink after arming is not read, and the new target's
// bytes never reach the result.
func TestWatchRefusesAReplacedPathOnPoll(t *testing.T) {
	dir := t.TempDir()
	watched := writeLog(t, dir, "original\n")
	other := filepath.Join(dir, "other.log")
	if err := os.WriteFile(other, []byte("SECRET\n"), 0o644); err != nil {
		t.Fatalf("writing the other file: %v", err)
	}
	env := poo.PrepareEnv{WorkingDir: dir}

	ticks := make(chan time.Time, 1)
	polled := make(chan struct{}, 1)
	var once sync.Once
	tool := wake.New(
		wake.WithTimer(neverTimer),
		wake.WithPoll(func(time.Duration) <-chan time.Time {
			once.Do(func() { polled <- struct{}{} })
			return ticks
		}),
	)
	p := prepareWatch(t, tool, `{"path":"app.log","pattern":"SECRET"}`, env)

	type callResult struct {
		res poo.ToolResult
		err error
	}
	done := make(chan callResult, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		res, err := tool.Call(ctx, p, poo.ToolEnv{PrepareEnv: env})
		done <- callResult{res: res, err: err}
	}()

	select {
	case <-polled:
	case <-ctx.Done():
		t.Fatal("the watch never polled")
	}
	if err := os.Remove(watched); err != nil {
		t.Fatalf("removing the watched file: %v", err)
	}
	if err := os.Symlink(other, watched); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	ticks <- time.Now()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("calling the wake: %v", got.err)
		}
		if got.res.IsError {
			t.Errorf("a changed path is an error result: %q", got.res.Text)
		}
		if strings.Contains(got.res.Text, "SECRET") {
			t.Errorf("the replaced target's bytes reached the result: %q", got.res.Text)
		}
		if !strings.Contains(strings.ToLower(got.res.Text), "changed") {
			t.Errorf("the result %q does not say the path changed", got.res.Text)
		}
	case <-ctx.Done():
		t.Fatal("the watch did not react to the replaced path")
	}
}
