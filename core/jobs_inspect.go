package core

import (
	"fmt"
	"strings"
	"time"
)

const (
	inspectMaxBytes = 4 << 10
	inspectMaxLines = 40
)

// Never call a tool or read its log under the session or output lock.
func (o *jobOutput) inspect() (logFile, text string, total int64) {
	if o == nil {
		return "", "(live output unavailable)", 0
	}
	o.progMu.Lock()
	logFile, tail, progress := o.logFile, o.tail, o.progressFn
	o.progMu.Unlock()
	switch {
	case tail != nil:
		text, total = tail(inspectMaxBytes)
		if total < 0 {
			return logFile, "(live output unavailable)", total
		}
	case progress != nil:
		text = progress()
		total = int64(len(text))
	default:
		return logFile, "(live output unavailable)", 0
	}
	text, _ = outputTail(text, inspectMaxLines, inspectMaxBytes)
	if text == "" {
		text = "(no output yet)"
	}
	return logFile, text, total
}

// A reset doesn't wait for earlier snapshots. A poll needs the verdict
// before it can return its result. Sequential calls have no slot.
type jobsPollSlot chan func()

func (slot jobsPollSlot) clear(s *Session) {
	if slot == nil {
		s.clearJobsPollKey()
	} else {
		slot <- s.clearJobsPollKey
	}
}

func (slot jobsPollSlot) check(apply func()) {
	if slot == nil {
		apply()
		return
	}
	done := make(chan struct{})
	slot <- func() {
		apply()
		close(done)
	}
	<-done
}

func (s *Session) inspectJob(runID, id string, poll jobsPollSlot) (ToolResult, error) {
	s.mu.Lock()
	if IsFeedOrigin(Origin(id)) {
		result, err := s.inspectFeedLocked(id)
		s.mu.Unlock()
		return result, err
	}
	job := s.jobs[id]
	if job == nil {
		s.mu.Unlock()
		return ToolResult{}, ErrUnknownJob
	}
	status, output, timeout := job.status, job.output, job.timeout.String()
	elapsed := time.Since(job.startedAt)
	if job.ended {
		elapsed = job.endedAt.Sub(job.startedAt)
		status = "ended (" + status + ")"
	}
	detach, completing := job.detach, job.completing
	guard := s.waitGuardEnabled() && !job.service && !job.ended
	s.mu.Unlock()

	detachable := false
	if detach != nil {
		claim := detach.currentClaim()
		detachable = !completing && status == JobRunning && claim == claimNone
		if claim == claimDetached {
			status, output = "detached", nil
		}
	}

	logFile, tail, total := output.inspect()
	if guard {
		// Ignore elapsed time: it changes on every poll, even for a silent job.
		key := fmt.Sprintf("inspect:%s:%s:%s:%d:%s", runID, id, status, total, tail)
		var repeat bool
		poll.check(func() {
			s.mu.Lock()
			repeat = s.lastJobsInspectKey == key
			s.lastJobsInspectKey = key
			if !repeat && s.run != nil && s.run.id == runID {
				s.run.waitPolls = 0
			}
			s.mu.Unlock()
		})
		if repeat {
			return ToolResult{}, WaitRefusalf("jobs: %s is unchanged. %s", id, JobWaitAdvice([]string{id}))
		}
	}
	kind := "bounded"
	if job.service {
		kind, timeout = "service", "session-lived"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "job: %s\ntool: %s\nkind: %s\nstatus: %s\nelapsed: %s\ntimeout: %s\n", id, job.tool, kind, status, elapsed.Round(time.Millisecond), timeout)
	if job.service {
		fmt.Fprintf(&b, "detachable: %t\n", detachable)
		if logFile != "" {
			fmt.Fprintf(&b, "log: %s\n", logFile)
		}
	}
	fmt.Fprintf(&b, "summary: %s\nOutput:\n%s", job.summary, tail)
	return ToolResult{Text: b.String()}, nil
}

func (s *Session) inspectFeedLocked(id string) (ToolResult, error) {
	f := s.feeds[id]
	if f == nil || !f.spec.targetsModel() {
		return ToolResult{}, ErrUnknownJob
	}
	var b strings.Builder
	fmt.Fprintf(&b, "feed: %s\nname: %s\nstatus: %s\n", id, f.name, f.status)
	if f.adHoc != nil {
		fmt.Fprintf(&b, "scope: ad-hoc (session)\nsession ad-hoc deliveries: %d\nsession ad-hoc wakes: %d\n", s.adHocDeliveries, s.adHocWakes)
	} else {
		b.WriteString("scope: configured\n")
	}
	if f.end.once {
		b.WriteString("once: true\n")
	}
	if f.end.untilJob != "" {
		fmt.Fprintf(&b, "until_job: %s\n", f.end.untilJob)
	}
	if f.lastError != "" {
		fmt.Fprintf(&b, "last error: %s\n", f.lastError)
	}
	return ToolResult{Text: b.String()}, nil
}
