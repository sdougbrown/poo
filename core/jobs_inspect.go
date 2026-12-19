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

func (s *Session) inspectJob(runID, id string) (ToolResult, error) {
	s.mu.Lock()
	if IsFeedOrigin(Origin(id)) {
		defer s.mu.Unlock()
		s.lastJobsPollKey = ""
		return s.inspectFeedLocked(id)
	}
	job := s.jobs[id]
	if job == nil {
		s.lastJobsPollKey = ""
		s.mu.Unlock()
		return ToolResult{}, ErrUnknownJob
	}
	status, output, timeout := job.status, job.output, job.timeout.String()
	elapsed := time.Since(job.startedAt)
	if job.ended {
		elapsed = job.endedAt.Sub(job.startedAt)
		status = "ended (" + status + ")"
	}
	if job.detach != nil {
		if _, detached := job.detach.detachedReceipt(); detached {
			status, output = "detached", nil
		}
	}
	guard := !job.service && !job.ended
	if !guard {
		s.lastJobsPollKey = ""
	}
	s.mu.Unlock()

	logFile, tail, total := output.inspect()
	if guard {
		// Ignore elapsed time: it changes on every poll, even for a silent job.
		key := fmt.Sprintf("inspect:%s:%s:%s:%d:%s", runID, id, status, total, tail)
		s.mu.Lock()
		repeat := s.lastJobsPollKey == key
		s.lastJobsPollKey = key
		s.mu.Unlock()
		if repeat {
			return ToolResult{}, InvalidArgsf("jobs: %s is unchanged; end your turn to wait for its result instead of polling", id)
		}
	}
	kind := "bounded"
	if job.service {
		kind, timeout = "service", "session-lived"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "job: %s\ntool: %s\nkind: %s\nstatus: %s\nelapsed: %s\ntimeout: %s\n", id, job.tool, kind, status, elapsed.Round(time.Millisecond), timeout)
	if job.service {
		fmt.Fprintf(&b, "detachable: %t\n", job.detach != nil && status == JobRunning)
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
