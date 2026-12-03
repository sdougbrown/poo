package wake_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/tool/wake"
)

// The wake snapshot's job tails: two lines of a running job's output,
// capped.

// TestWakeSnapshotRendersJobTails covers a job with a tail and one
// without.
func TestWakeSnapshotRendersJobTails(t *testing.T) {
	tool := wake.New(wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1}`)
	env := poo.ToolEnv{Jobs: func() []poo.JobInfo {
		return []poo.JobInfo{
			{
				JobID:  "j1",
				Tool:   "bash",
				Status: poo.JobRunning,
				Tail:   []string{"line one", "line two"},
			},
			{JobID: "j2", Tool: poo.FeedToolName, Status: poo.JobHeld},
		}
	}}

	res, err := tool.Call(context.Background(), p, env)
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if want := "j1 · bash · - · running\n  line one\n  line two"; !strings.Contains(res.Text, want) {
		t.Errorf("the snapshot %q does not contain %q", res.Text, want)
	}
	withoutTail := "j2 · feed · - · held"
	if !strings.HasSuffix(res.Text, withoutTail) {
		t.Errorf("the snapshot %q does not end with the tail-less job %q", res.Text, withoutTail)
	}
}

// TestWakeSnapshotCapsJobTailsAtTwoLines covers the per-job line cap.
func TestWakeSnapshotCapsJobTailsAtTwoLines(t *testing.T) {
	tool := wake.New(wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1}`)
	env := poo.ToolEnv{Jobs: func() []poo.JobInfo {
		return []poo.JobInfo{{
			JobID:  "j1",
			Tool:   "bash",
			Status: poo.JobRunning,
			Tail:   []string{"first", "second", "third"},
		}}
	}}

	res, err := tool.Call(context.Background(), p, env)
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if want := "j1 · bash · - · running\n  first\n  second"; !strings.Contains(res.Text, want) {
		t.Errorf("the snapshot %q does not contain %q", res.Text, want)
	}
	if strings.Contains(res.Text, "third") {
		t.Errorf("the snapshot carries a third tail line: %q", res.Text)
	}
}

// TestWakeSnapshotCapsATailLine covers the per-line cap.
func TestWakeSnapshotCapsATailLine(t *testing.T) {
	tool := wake.New(wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1}`)
	long := strings.Repeat("x", 300)
	env := poo.ToolEnv{Jobs: func() []poo.JobInfo {
		return []poo.JobInfo{{
			JobID:  "j1",
			Tool:   "bash",
			Status: poo.JobRunning,
			Tail:   []string{long},
		}}
	}}

	res, err := tool.Call(context.Background(), p, env)
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	for _, line := range strings.Split(res.Text, "\n") {
		if !strings.HasPrefix(line, "  ") {
			continue
		}
		if got := len([]rune(strings.TrimPrefix(line, "  "))); got != 200 {
			t.Errorf("the tail line has %d characters, want 200", got)
		}
		if !strings.HasSuffix(line, "…") {
			t.Errorf("the tail line %q does not say it was cut", line)
		}
	}
}

// TestWakeSnapshotCapsTheWholeList covers the total-line cap when every
// job carries a tail.
func TestWakeSnapshotCapsTheWholeList(t *testing.T) {
	tool := wake.New(wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1}`)
	env := poo.ToolEnv{Jobs: func() []poo.JobInfo {
		jobs := make([]poo.JobInfo, 30)
		for i := range jobs {
			jobs[i] = poo.JobInfo{
				JobID:  fmt.Sprintf("j%d", i+1),
				Tool:   "bash",
				Status: poo.JobRunning,
				Tail:   []string{"one", "two"},
			}
		}
		return jobs
	}}

	res, err := tool.Call(context.Background(), p, env)
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if lines := strings.Count(res.Text, "\n") + 1; lines > wake.SnapshotMaxLines+1 {
		t.Errorf("the snapshot has %d lines, want at most %d", lines, wake.SnapshotMaxLines+1)
	}
	if !strings.Contains(res.Text, "more") {
		t.Errorf("the snapshot does not say jobs were left out: %q", res.Text)
	}
}
