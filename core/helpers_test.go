package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// The tests drive a session through the public API: a session is built,
// a prompt starts a run, and the run's result says how it ended.

// fakeResponse is one scripted response.
type fakeResponse struct {
	// text is the assistant's text.
	text string
	// calls are the tool calls the model asked for.
	calls []core.ToolCall
	// thinking is the assistant's reasoning, if any.
	thinking string
	// finish is why the model stopped.
	finish core.FinishReason
	// err is the failure the request returns, if any.
	err error
	// fail is the failure the stream reports after its events, if any.
	fail error
	// usage is the accounting the stream reports, if any.
	usage *core.UsageReport
}

// scriptedLen is how many turns a scripted transport holds.
//
// The last response repeats up to it, so a test that scripts one answer
// for a run of many turns does not have to write the answer out each time.
const scriptedLen = 256

// scripted returns a pootest transport that serves the responses in order
// and then repeats the last one.
func scripted(responses []fakeResponse) *pootest.Transport {
	turns := make([]pootest.Turn, 0, scriptedLen)
	for i := 0; i < scriptedLen && len(responses) > 0; i++ {
		r := responses[len(responses)-1]
		if i < len(responses) {
			r = responses[i]
		}
		turns = append(turns, r.turn())
	}
	return pootest.NewTransport(turns...)
}

// gatedTransport holds its first request until the test lets it go, so a
// steer can be queued while the turn it steers is still running. A fast
// scripted turn otherwise settles before the test's Send lands.
type gatedTransport struct {
	*pootest.Transport
	// entered closes when the first request is inside the transport.
	entered chan struct{}
	// release lets that request through.
	release chan struct{}
	once    sync.Once
}

func newGatedTransport(t *testing.T, turns ...pootest.Turn) *gatedTransport {
	t.Helper()
	return &gatedTransport{
		Transport: pootest.NewTransport(turns...),
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
}

func (g *gatedTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	first := false
	g.once.Do(func() {
		first = true
		close(g.entered)
	})
	if first {
		<-g.release
	}
	return g.Transport.Stream(ctx, req)
}

// turn converts a response into the scripted transport's turn.
func (r fakeResponse) turn() pootest.Turn {
	t := pootest.Turn{
		Text:     r.text,
		Thinking: r.thinking,
		Finish:   string(r.finish),
		Err:      r.err,
		Fail:     r.fail,
	}
	for _, c := range r.calls {
		t.Calls = append(t.Calls, pootest.Call{Name: c.Name, Arguments: c.Arguments, ID: c.CallID})
	}
	if r.usage != nil {
		t.InputTokens = r.usage.InputTokens
		t.OutputTokens = r.usage.OutputTokens
		t.CacheReadTokens = r.usage.CacheReadTokens
	}
	return t
}

// events turns a response into the events a stream yields.
func (r fakeResponse) events() []core.StreamItem {
	var events []core.StreamItem
	if r.thinking != "" {
		events = append(events, core.StreamItem{
			Kind:  "delta",
			Delta: &core.Delta{Kind: "thinking", Text: r.thinking},
		})
	}
	if r.text != "" {
		events = append(events, core.StreamItem{
			Kind:  "delta",
			Delta: &core.Delta{Kind: "text", Text: r.text},
		})
	}
	for _, c := range r.calls {
		events = append(events, core.StreamItem{
			Kind: "tool_call",
			ToolCall: &core.ToolCallDelta{
				Index:     0,
				ID:        c.CallID,
				Name:      c.Name,
				Arguments: c.Arguments,
				Complete:  true,
			},
		})
	}
	finish := r.finish
	if finish == "" {
		finish = core.FinishStop
	}
	events = append(events, core.StreamItem{Kind: "finish", FinishReason: finish})
	if r.usage != nil {
		events = append(events, core.StreamItem{Kind: "usage", Usage: r.usage})
	}
	return events
}

// fakeReader yields a fixed set of events.
type fakeReader struct {
	events []core.StreamItem
	index  int
}

// Next returns the next event.
func (r *fakeReader) Next() (core.StreamItem, error) {
	if r.index >= len(r.events) {
		return core.StreamItem{}, io.EOF
	}
	ev := r.events[r.index]
	r.index++
	return ev, nil
}

// Close releases the reader.
func (r *fakeReader) Close() error { return nil }

// recordingSink collects the records a run writes.
// recordingSink is the root tests' sink. The stamping, the write
// serialization and the record accessors are pootest.Sink's; the type
// stays for the field literals and adds the name counter.
type recordingSink struct {
	pootest.Sink
}

// count returns how many records carry a name.
func (s *recordingSink) count(name string) int {
	n := 0
	for _, rec := range s.Records() {
		if rec.Meta().Record == name {
			n++
		}
	}
	return n
}

// sinkWaitCap is the hang guard for the sink's signal-based waits. The waits
// end on the sink's own signal, so a healthy settle is fast and the cap only
// catches a signal that never comes; under CI load a settle can take longer
// than any fixed budget, so the cap is not a deadline the runner can outpace.
const sinkWaitCap = 60 * time.Second

// awaitSignal waits for the value or the close the test's own seam
// sends, failing instead of hanging when it never comes.
//
// The signal comes from the goroutine the test is driving, so the cap is
// the hang guard, not a deadline: a signal that never comes is a strand
// in the session, and the failure says which signal it was.
func awaitSignal[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(sinkWaitCap):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// waitRecords waits until the sink holds at least n records named
// name, on the sink's own signal rather than a poll.
//
// Like waitForSink, the cap is the hang guard, and the failure carries
// every goroutine's stack: a wait the cap ends is a signal that never
// came, and the strand names the goroutine that holds the record up.
func waitRecords(t *testing.T, s *recordingSink, name string, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), sinkWaitCap)
	defer cancel()
	if err := s.WaitRecords(ctx, name, n); err == nil {
		return
	}
	// The same growing buffer as waitForSink: the dump must not
	// truncate mid-list.
	stacks := make([]byte, 1<<20)
	for {
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			stacks = stacks[:n]
			break
		}
		stacks = make([]byte, 2*len(stacks))
	}
	t.Fatalf("timed out waiting for %d %s records (the sink holds %d)\n%s", n, name, s.count(name), stacks)
}

// waitForSink waits for the sink's contents to satisfy cond, on the
// sink's own signal instead of a poll loop.
//
// The cap is the hang guard: a healthy settle is fast, so a wait the cap
// ends is a signal that never came — a strand in the session, not a slow
// append. The failure carries every goroutine's stack, so the strand
// names the goroutine that holds the delivery up.
func waitForSink(t *testing.T, sink *recordingSink, what string, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), sinkWaitCap)
	defer cancel()
	if err := sink.WaitFunc(ctx, cond); err == nil {
		return
	}
	// The strand's evidence: what every goroutine was doing when the
	// signal the wait waits on never came. The buffer is doubled until
	// every stack fits, so a truncated list never hides the holder.
	stacks := make([]byte, 1<<20)
	for {
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			stacks = stacks[:n]
			break
		}
		stacks = make([]byte, 2*len(stacks))
	}
	t.Fatalf("timed out waiting for %s (the sink holds %s)\n%s", what, strings.Join(sink.Names(), " "), stacks)
}

// messages returns the message records, in order.
func (s *recordingSink) messages() []*core.MessageRecord { return s.Messages() }

// allRecords returns every record the sink kept.
func (s *recordingSink) allRecords() []core.Record { return s.Records() }

// namedTool is an echo tool under a different name.
//
// The name is what the model calls it by, and the before-tool hooks
// see it.
type namedTool struct {
	echoTool
	// name is the tool's name.
	name string
	// schema overrides the echo schema when a test needs the tool to take
	// the arguments a real tool of that name takes.
	schema json.RawMessage
}

// Spec describes the tool under its own name.
func (t *namedTool) Spec() core.ToolSpec {
	spec := t.echoTool.Spec()
	spec.Name = t.name
	if len(t.schema) > 0 {
		spec.Schema = t.schema
	}
	return spec
}

// echoTool is a tool that records what it was asked to do.
//
// The recording is guarded, because a read-only batch runs its calls at
// the same time.
type echoTool struct {
	// mu guards calls.
	mu sync.Mutex
	// calls holds the arguments the tool received.
	calls []string
	// envs holds the environment of every call, in order.
	envs []core.ToolEnv
	// result is the text the tool returns.
	result string
	// class is the tool's side-effect class.
	class core.ToolKind
	// background is the tool's background mode.
	background core.Background
	// primaryArg names the tool's primary argument.
	primaryArg string
	// prepareErr is the failure Prepare returns, when it is set.
	prepareErr error
	// call is called with the call's context, so a test can act at a
	// known point without a sleep.
	call func(ctx context.Context) (core.ToolResult, error)
}

// Calls returns the arguments the tool received, in order.
func (t *echoTool) Calls() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.calls...)
}

// Envs returns the environment of every call, in order.
func (t *echoTool) Envs() []core.ToolEnv {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]core.ToolEnv(nil), t.envs...)
}

// Spec describes the tool.
func (t *echoTool) Spec() core.ToolSpec {
	class := t.class
	if class == "" {
		class = core.ClassReadOnly
	}
	return core.ToolSpec{
		Name:        "echo",
		Description: "echo the argument back",
		Schema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"n":{"type":"number"},"offset":{"type":"number"}},"additionalProperties":false}`),
		Class:       class,
		Background:  t.background,
		PrimaryArg:  t.primaryArg,
	}
}

// Prepare accepts anything.
func (t *echoTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	if t.prepareErr != nil {
		return nil, t.prepareErr
	}
	return echoPrepared{text: string(raw)}, nil
}

// Call records the call and returns the result.
func (t *echoTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	p := in.(echoPrepared)
	t.mu.Lock()
	t.calls = append(t.calls, p.text)
	t.envs = append(t.envs, env)
	t.mu.Unlock()
	if t.call != nil {
		return t.call(ctx)
	}
	return core.ToolResult{Text: t.result}, nil
}

// echoPrepared is a prepared echo call.
type echoPrepared struct {
	text string
}

// Summary describes the call.
func (p echoPrepared) Summary() string { return p.text }

// testOptions builds the options for a test session.
func testOptions(t *testing.T, tr core.ChatTransport, tool *echoTool, sink core.RecordSink) core.Options {
	t.Helper()
	return core.Options{
		Transport: tr,
		Tools: map[string]core.Tool{
			"echo": tool,
		},
		ToolOrder:    []string{"echo"},
		Sink:         sink,
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "test-model", ContextLimit: 32768, Ops: []core.Op{core.OpChat, core.OpCompact}},
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	}
}

// newTestSession builds a session for a test.
//
// The session is closed when the test ends.
func newTestSession(t *testing.T, opts core.Options, fns ...core.Option) *core.Session {
	t.Helper()
	s, err := core.New(opts, fns...)
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	t.Cleanup(func() { checkTransitions(t, s) })
	t.Cleanup(func() { s.Close() })
	return s
}

// checkTransitions fails the test for every state change the session made
// that the transition table does not list.
func checkTransitions(t *testing.T, s *core.Session) {
	t.Helper()
	from := core.StateIdle
	for _, to := range s.Transitions() {
		if !core.IsLegal(from, to) {
			t.Errorf("the session moved %s -> %s, which the transition table does not list", from, to)
		}
		from = to
	}
}

// runSession prompts a session and waits for the run to settle.
func runSession(t *testing.T, s *core.Session, prompt string) core.Result {
	t.Helper()
	if _, err := s.Prompt(context.Background(), prompt); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	return res
}

// promptUntilSettled prompts a session and waits for the run to
// settle, retrying while a wake still holds the session busy.
//
// A wake unwinds on the idle pump's goroutine and can still be
// admitting when the prompt arrives, so a busy refusal is that race,
// not a broken session: the prompt retries until it is accepted, and
// the wait covers the accepted run. onBusy, when not nil, runs after
// each refusal.
func promptUntilSettled(t *testing.T, s *core.Session, prompt string, onBusy func()) core.Result {
	t.Helper()
	for {
		_, err := s.Prompt(context.Background(), prompt)
		if err == nil {
			break
		}
		if !errors.Is(err, core.ErrBusy) {
			t.Fatalf("starting the run: %v", err)
		}
		if onBusy != nil {
			onBusy()
		}
		waitFor(t, "the busy run to settle", func() bool {
			return s.State() == core.StateSettled
		})
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	return res
}

// usageReader is a stream reader that fails and reports the usage of
// the request it read.
//
// It is the shape a transport has when its stream breaks before the
// endpoint's usage chunk arrives.
type usageReader struct {
	// usage is the report the reader holds.
	usage *core.UsageReport
	// sent reports whether the reader already gave its usage out.
	sent bool
}

// Next fails the stream without yielding an event.
func (r *usageReader) Next() (core.StreamItem, error) {
	if r.sent {
		return core.StreamItem{}, io.EOF
	}
	r.sent = true
	return core.StreamItem{}, &core.ProviderError{
		Kind:    core.ProviderKindNetwork,
		Message: "the stream broke",
	}
}

// Close releases the reader.
func (r *usageReader) Close() error { return nil }

// ReportUsage returns the usage the request produced.
func (r *usageReader) ReportUsage() *core.UsageReport { return r.usage }

// usageTransport answers with a reader that reports its usage.
type usageTransport struct {
	// reader is the reader the transport hands out.
	reader *usageReader
}

// Stream hands out the reader.
func (t *usageTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	return t.reader, core.Rendered{API: core.APIChatCompletions}, nil
}

// Fork is not implemented by the fake: the compaction seam's fork is
// exercised with the scripted transport.
func (t *usageTransport) Fork(ctx context.Context, prev core.Rendered, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.StreamReader, error) {
	return nil, fmt.Errorf("usageTransport: no fork")
}

// errNoFork is the error the fake transports return for a fork.
var errNoFork = errors.New("the fake transport has no fork")

// toolCallTurn is a response whose turn asks for one echo call.
func toolCallTurn() fakeResponse {
	return fakeResponse{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}}
}

// summaryCompaction is a compaction that replaces the first turn with a
// summary message.
func summaryCompaction() core.Compaction {
	return core.Compaction{Strategy: "summary", Replace: &core.RangeReplacement{
		Cut:      core.TurnRange{First: 1, Last: 1},
		Messages: []core.Message{core.NewTextMessage(core.RoleUser, "summary")},
	}}
}

// windowCompaction is a compaction that hands back a provider window.
func windowCompaction() core.Compaction {
	return core.Compaction{Strategy: "native", Window: &core.ProviderWindow{Items: []core.ContentBlock{{
		Kind: core.ContentProvider,
		Provider: &core.ProviderBlock{
			API:      core.APIChatCompletions,
			Type:     "compaction",
			Required: true,
			Data:     []byte(`{"fake":true}`),
		},
	}}}}
}

// scriptedCompactor is a compactor whose two decisions the test scripts.
type scriptedCompactor struct {
	should  func(core.View, core.ContextBudget) bool
	compact func(context.Context, core.CompactionEnv) (core.Compaction, error)
}

func (c *scriptedCompactor) ShouldCompact(v core.View, b core.ContextBudget) bool {
	return c.should(v, b)
}

func (c *scriptedCompactor) Compact(ctx context.Context, v core.CompactionEnv) (core.Compaction, error) {
	return c.compact(ctx, v)
}

// heldToolCallReader yields one complete tool call and then waits for the
// context to end, so a test can hold the turn open.
type heldToolCallReader struct {
	ctx     context.Context
	started chan struct{}
	sent    bool
}

func (r *heldToolCallReader) Next() (core.StreamItem, error) {
	if !r.sent {
		r.sent = true
		return core.StreamItem{Kind: "tool_call", ToolCall: &core.ToolCallDelta{Index: 0, ID: "c2", Name: "echo", Arguments: []byte(`{}`), Complete: true}}, nil
	}
	close(r.started)
	<-r.ctx.Done()
	return core.StreamItem{}, r.ctx.Err()
}

func (*heldToolCallReader) Close() error { return nil }

// holdPrepared is a prepared call for holdTool.
type holdPrepared struct{ text string }

// Summary describes the call.
func (p holdPrepared) Summary() string { return p.text }

// holdTool is a tool a test can hold open and stop.
type holdTool struct {
	name       string
	partial    string
	block      bool
	background core.Background

	mu      sync.Mutex
	calls   int
	started chan struct{}
}

// newHoldTool returns a tool that returns its partial output.
func newHoldTool(name, partial string) *holdTool {
	return &holdTool{name: name, partial: partial, started: make(chan struct{}, 16)}
}

// Spec describes the tool.
func (t *holdTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        t.name,
		Description: "a tool the test can hold open",
		Schema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"additionalProperties":false}`),
		Class:       core.ClassSideEffecting,
		Background:  t.background,
	}
}

// Prepare accepts anything.
func (t *holdTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	var a struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &a)
	return holdPrepared{text: a.Text}, nil
}

// Call records the call and waits when the tool is told to block.
func (t *holdTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	t.mu.Lock()
	t.calls++
	t.mu.Unlock()
	select {
	case t.started <- struct{}{}:
	default:
	}
	if t.block {
		<-ctx.Done()
	}
	return core.ToolResult{Text: t.partial}, nil
}

// Calls returns how many times the tool ran.
func (t *holdTool) Calls() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls
}

// oneToolOptions builds the options for a one-tool session.
func oneToolOptions(t *testing.T, tr core.ChatTransport, tool core.Tool, sink core.RecordSink) core.Options {
	t.Helper()
	return core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{tool.Spec().Name: tool},
		ToolOrder:  []string{tool.Spec().Name},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}
}

// backgroundCall is a call of a tool the test can hold open.
func backgroundCall(name, text string) core.ToolCall {
	raw, _ := json.Marshal(map[string]any{"text": text, "background": true})
	return core.ToolCall{CallID: "call_" + text, Name: name, Arguments: raw}
}

// jobEndedRecord returns the job.ended record the sink holds.
func jobEndedRecord(t *testing.T, sink *recordingSink) *core.JobEndedRecord {
	t.Helper()
	for _, rec := range sink.allRecords() {
		if ended, ok := rec.(*core.JobEndedRecord); ok {
			return ended
		}
	}
	t.Fatal("the store holds no job.ended record")
	return nil
}

// sinkJSON renders every record as JSON, so a test can look for a
// secret anywhere in the store.
func sinkJSON(sink *recordingSink, needle string) string {
	var b strings.Builder
	for _, rec := range sink.allRecords() {
		raw, err := json.Marshal(rec)
		if err != nil || !strings.Contains(string(raw), needle) {
			continue
		}
		b.Write(raw)
		b.WriteString("\n")
	}
	return b.String()
}

// afterToolFunc adapts a function to an after-tool hook.
type afterToolFunc func(core.HookContext, core.ToolCallInfo, core.ToolResult) (core.ResultDecision, error)

// AfterTool calls the function.
func (f afterToolFunc) AfterTool(ctx core.HookContext, info core.ToolCallInfo, result core.ToolResult) (core.ResultDecision, error) {
	return f(ctx, info, result)
}

// beforeRunFunc adapts a function to a before-run hook.
type beforeRunFunc func(core.HookContext, core.RunTrigger) (core.StartDecision, error)

// BeforeRun calls the function.
func (f beforeRunFunc) BeforeRun(ctx core.HookContext, trigger core.RunTrigger) (core.StartDecision, error) {
	return f(ctx, trigger)
}

// afterTurnFunc adapts a function to an after-turn hook.
type afterTurnFunc func(core.HookContext) (core.TurnDecision, error)

// AfterTurn calls the function.
func (f afterTurnFunc) AfterTurn(ctx core.HookContext) (core.TurnDecision, error) {
	return f(ctx)
}

// beforeSettleFunc adapts a function to a before-settle hook.
type beforeSettleFunc func(core.HookContext, core.Reason) (core.SettleDecision, error)

// BeforeSettle calls the function.
func (f beforeSettleFunc) BeforeSettle(ctx core.HookContext, candidate core.Reason) (core.SettleDecision, error) {
	return f(ctx, candidate)
}
