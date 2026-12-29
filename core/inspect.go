package core

import (
	"context"
	"maps"
	"slices"
	"time"
)

// Inspection is the metadata a local operator can read without the run lock.
// It excludes the transcript, tool arguments, permission details and errors.
type Inspection struct {
	SessionID          string                 `json:"session_id"`
	WorkingDir         string                 `json:"working_dir"`
	Model              string                 `json:"model"`
	RunID              string                 `json:"run_id,omitempty"`
	State              State                  `json:"state"`
	Wait               string                 `json:"wait"`
	Since              time.Time              `json:"since,omitzero"`
	PendingInputs      map[InputMode]int      `json:"pending_inputs,omitempty"`
	PendingPermissions int                    `json:"pending_permissions"`
	Tools              []InspectedTool        `json:"tools,omitempty"`
	Requests           []InspectedRequest     `json:"requests,omitempty"`
	Transitions        []InspectionTransition `json:"transitions,omitempty"`
}

type InspectedTool struct {
	JobID     string    `json:"job_id,omitempty"`
	Tool      string    `json:"tool"`
	StartedAt time.Time `json:"started_at,omitzero"`
}

type InspectionTransition struct {
	At    time.Time `json:"at"`
	Phase string    `json:"phase"`
}

// InspectedRequest records the main model request and its latest HTTP attempt.
type InspectedRequest struct {
	RunID           string        `json:"run_id"`
	Turn            int           `json:"turn"`
	StartedAt       time.Time     `json:"started_at"`
	EndedAt         time.Time     `json:"ended_at,omitzero"`
	Outcome         string        `json:"outcome"`
	Attempt         int           `json:"attempt,omitempty"`
	SentAt          time.Time     `json:"sent_at,omitzero"`
	Deadline        time.Time     `json:"deadline,omitzero"`
	Status          int           `json:"status,omitempty"`
	RequestID       string        `json:"request_id,omitempty"`
	HeadersAt       time.Time     `json:"headers_at,omitzero"`
	IdleTimeout     time.Duration `json:"idle_timeout_ns"`
	ProgressTimeout time.Duration `json:"progress_timeout_ns"`
	Bytes           int64         `json:"bytes"`
	LastByte        time.Time     `json:"last_byte,omitzero"`
	Events          int64         `json:"events"`
	LastEvent       time.Time     `json:"last_event,omitzero"`
	Outputs         int64         `json:"outputs"`
	LastOutput      time.Time     `json:"last_output,omitzero"`
	OutputKind      string        `json:"output_kind,omitempty"`
	// Sent describes the request body, once the transport has returned.
	Sent *RequestMeta `json:"sent,omitempty"`
}

// The event bus owns the counters alongside live state. Sampling them never
// publishes a revision or makes a reader walk the event log.
type inspection struct {
	state       State
	phase       string
	since       time.Time
	pending     map[InputMode]int
	started     map[string]time.Time
	transitions []InspectionTransition
	requests    []InspectedRequest
	active      *RequestTrace
}

func (s *Session) Inspect() Inspection {
	b := s.events
	b.mu.Lock()
	defer b.mu.Unlock()
	d := &b.inspect
	v := Inspection{SessionID: b.live.Session.ID, WorkingDir: b.live.Session.WorkingDir, Model: b.live.Model.Chat,
		State: d.state, Wait: d.phase, Since: d.since, PendingPermissions: len(b.live.Asks),
		PendingInputs: maps.Clone(d.pending), Transitions: slices.Clone(d.transitions), Requests: slices.Clone(d.requests)}
	if v.State == "" {
		v.State, v.Wait = StateIdle, string(StateIdle)
	}
	if r := b.live.Run; r != nil {
		v.RunID = r.ID
	}
	for _, handle := range slices.Sorted(maps.Keys(b.live.Calls)) {
		started, running := d.started[handle]
		if !running {
			continue
		}
		v.Tools = append(v.Tools, InspectedTool{Tool: b.live.Calls[handle].Tool, StartedAt: started})
		if d.state == StateExecuting {
			if v.Wait != "tool" || started.Before(v.Since) {
				v.Wait, v.Since = "tool", started
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(b.live.Jobs)) {
		job := b.live.Jobs[id]
		if job.Status != JobRunning {
			continue
		}
		if _, foreground := b.live.Calls[job.Handle]; foreground {
			continue
		}
		started, ok := d.started[job.Handle]
		if !ok {
			started, _ = time.Parse(time.RFC3339Nano, job.StartedAt)
		}
		v.Tools = append(v.Tools, InspectedTool{Tool: job.Tool, JobID: id, StartedAt: started})
	}
	return v
}

func (d *inspection) note(phase string) {
	if len(d.transitions) == 32 {
		d.transitions = slices.Delete(d.transitions, 0, 1)
	}
	d.transitions = append(d.transitions, InspectionTransition{time.Now().UTC(), phase})
}

func (d *inspection) wait(phase string) {
	d.note(phase)
	d.phase, d.since = phase, d.transitions[len(d.transitions)-1].At
}

func (s *Session) inspectStateLocked(state State) {
	b := s.events
	b.mu.Lock()
	defer b.mu.Unlock()
	d := &b.inspect
	d.state = state
	if state == StateSettling && d.active != nil {
		d.finish("cancelled")
	}
	switch state {
	case StateSettled:
		// A reserved job can outlive the run before its live row appears.
		var keep map[string]time.Time
		for _, job := range s.jobs {
			if started, ok := d.started[job.handle]; ok && job.status == JobRunning {
				if keep == nil {
					keep = make(map[string]time.Time)
				}
				keep[job.handle] = started
			}
		}
		d.started = keep
		d.wait(string(state))
	case StateExecuting:
		if d.phase != "dispatch" {
			d.wait("dispatch")
		}
	case StateRequesting:
		d.wait("preparing")
	default:
		d.wait(string(state))
	}
}

func (d *inspection) input(name EventName, payload map[string]any) {
	mode, _ := payload["mode"].(string)
	m := InputMode(mode)
	if m != Steer && m != Interrupt && m != FollowUp {
		return
	}
	if name == EventInputQueued {
		if d.pending == nil {
			d.pending = make(map[InputMode]int)
		}
		d.pending[m]++
	} else if d.pending[m] > 1 {
		d.pending[m]--
	} else {
		delete(d.pending, m)
	}
	d.note(string(name) + ":" + mode)
}

func (b *eventBus) toolStarted(handle string) {
	b.mu.Lock()
	d := &b.inspect
	if d.started == nil {
		d.started = make(map[string]time.Time)
	}
	d.started[handle] = time.Now().UTC()
	d.note("tool.started")
	b.mu.Unlock()
}

func (b *eventBus) toolEnded(handle, runID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.inspect.started, handle)
	if r := b.live.Run; r != nil && r.ID == runID && b.inspect.state == StateExecuting {
		b.inspect.wait("tool_result")
	}
}

func (b *eventBus) batchPhase(runID, phase string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.live.Run; r != nil && r.ID == runID && b.inspect.state == StateExecuting && b.inspect.phase != phase {
		b.inspect.wait(phase)
	}
}

// RequestTrace ties progress to a single request. A cancelled reader may
// return after settlement, even during a new run.
type RequestTrace struct{ bus *eventBus }
type traceKey struct{}

func (b *eventBus) beginRequest(ctx context.Context, runID string, turn, attemptBase int) context.Context {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := &b.inspect
	if r := b.live.Run; r == nil || r.ID != runID || d.state == StateSettling || d.state == StateSettled {
		return ctx
	}
	if i := len(d.requests) - 1; i >= 0 && d.requests[i].RunID == runID && d.requests[i].Turn == turn {
		row := &d.requests[i]
		row.EndedAt, row.Outcome, row.Attempt, row.Sent = time.Time{}, "active", attemptBase, nil
	} else {
		if len(d.requests) == 4 {
			d.requests = slices.Delete(d.requests, 0, 1)
		}
		d.requests = append(d.requests, InspectedRequest{RunID: runID, Turn: turn, StartedAt: time.Now().UTC(), Outcome: "active"})
	}
	d.active = &RequestTrace{bus: b}
	d.wait("provider")
	return context.WithValue(ctx, traceKey{}, d.active)
}

// RequestTraceFrom returns nil outside the main run's model request.
func RequestTraceFrom(ctx context.Context) *RequestTrace {
	t, _ := ctx.Value(traceKey{}).(*RequestTrace)
	return t
}

func (t *RequestTrace) update(fn func(*inspection, *InspectedRequest)) {
	if t == nil {
		return
	}
	t.bus.mu.Lock()
	defer t.bus.mu.Unlock()
	d := &t.bus.inspect
	if d.active == t {
		fn(d, &d.requests[len(d.requests)-1])
	}
}

func (t *RequestTrace) Sent(deadline time.Time, idle, progress time.Duration) {
	t.update(func(d *inspection, r *InspectedRequest) {
		*r = InspectedRequest{RunID: r.RunID, Turn: r.Turn, StartedAt: r.StartedAt, Outcome: "active", Attempt: r.Attempt + 1,
			SentAt: time.Now().UTC(), Deadline: deadline.UTC(), IdleTimeout: idle, ProgressTimeout: progress,
			// A retry inside the stream resends the body already described.
			Sent: r.Sent}
		d.wait("headers")
	})
}

func (t *RequestTrace) sent(meta *RequestMeta) {
	t.update(func(_ *inspection, r *InspectedRequest) { r.Sent = meta })
}

func (t *RequestTrace) Headers(status int) { t.HeadersWithRequestID(status, "") }

func (t *RequestTrace) HeadersWithRequestID(status int, id string) {
	t.update(func(d *inspection, r *InspectedRequest) {
		r.RequestID = id
		r.Status, r.HeadersAt = status, time.Now().UTC()
		d.wait("body")
	})
}

func (t *RequestTrace) Retry() {
	t.update(func(d *inspection, _ *InspectedRequest) { d.wait("retry") })
}

func (t *RequestTrace) Streaming() {
	t.update(func(d *inspection, _ *InspectedRequest) {
		if d.state == StateStreaming {
			d.wait("streaming")
		}
	})
}

func (t *RequestTrace) ReadBytes(n int) {
	t.update(func(_ *inspection, r *InspectedRequest) { r.Bytes += int64(n); r.LastByte = time.Now().UTC() })
}

func (t *RequestTrace) Event() {
	t.update(func(_ *inspection, r *InspectedRequest) { r.Events++; r.LastEvent = time.Now().UTC() })
}

func (t *RequestTrace) output(kind string) {
	t.update(func(_ *inspection, r *InspectedRequest) {
		r.Outputs++
		r.LastOutput, r.OutputKind = time.Now().UTC(), kind
	})
}

func (d *inspection) finish(outcome string) {
	r := &d.requests[len(d.requests)-1]
	r.EndedAt, r.Outcome = time.Now().UTC(), outcome
	d.active = nil
	d.note("provider." + outcome)
}

func (t *RequestTrace) end(ctx context.Context, resp *response, err error) {
	t.update(func(d *inspection, r *InspectedRequest) {
		if resp != nil {
			resp.requestID = r.RequestID
		}
		switch {
		case ctx.Err() != nil:
			d.finish("cancelled")
		case err != nil:
			d.finish("failed")
		default:
			d.finish("completed")
		}
		if err == nil && resp != nil && len(resp.calls) > 0 {
			d.wait("dispatch")
		} else {
			d.wait("turn_end")
		}
	})
}
