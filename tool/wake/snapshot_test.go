package wake_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/tool/wake"
)

// The wake snapshot's job tails: the core provides them capped, so the
// wake renders them as they arrive and only bounds the whole list.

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
	feedRow := "j2 · feed · held · -"
	if !strings.Contains(res.Text, feedRow) {
		t.Errorf("the snapshot %q does not contain the feed row %q", res.Text, feedRow)
	}
	if !strings.HasSuffix(res.Text, poo.RunningJobsHintText) {
		t.Errorf("the snapshot %q does not end with the running-jobs hint", res.Text)
	}
}

// TestWakeSnapshotRendersTheProvidedTail covers the split of work: the
// core caps the tail's line count, so the wake renders what it is given.
func TestWakeSnapshotRendersTheProvidedTail(t *testing.T) {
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
	if want := "j1 · bash · - · running\n  first\n  second\n  third"; !strings.Contains(res.Text, want) {
		t.Errorf("the snapshot %q does not contain %q", res.Text, want)
	}
}

// TestWakeSnapshotRendersALongTailLine covers the other half: the core
// caps each line, so the wake does not shorten it again.
func TestWakeSnapshotRendersALongTailLine(t *testing.T) {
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
	if !strings.Contains(res.Text, "\n  "+long) {
		t.Errorf("the snapshot does not carry the tail line as the core gave it: %q", res.Text)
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
