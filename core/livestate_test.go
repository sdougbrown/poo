package core_test

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
)

// liveStateSession builds the session the live-state tests read.
//
// The session has no run: the tests stage the fields they read, so nothing
// but the identity, the model and the context limit comes from the
// construction.
func liveStateSession(t *testing.T, fns ...core.Option) *core.Session {
	t.Helper()
	return newTestSession(t, liveStateOptions(t), fns...)
}

// liveStateSessionOn builds the live-state session on the given model, so a
// test reads the identity the model's own names publish.
func liveStateSessionOn(t *testing.T, model core.ModelInfo) *core.Session {
	t.Helper()
	opts := liveStateOptions(t)
	opts.Model = model
	return newTestSession(t, opts)
}

// liveStateOptions returns the options liveStateSession builds on.
func liveStateOptions(t *testing.T) core.Options {
	t.Helper()
	return core.Options{
		Transport: scripted(nil),
		SessionID: "live-1",
		Model: core.ModelInfo{
			ModelID:         "test-model",
			ContextLimit:    8192,
			InputLimit:      4096,
			MaxOutput:       2048,
			Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: "reasoning_effort"},
			ReasoningLevels: []string{"off", "low", "high"},
		},
		ReasoningEffort: "low",
		SystemPrompt:    "the system prompt",
		WorkingDir:      t.TempDir(),
		SessionDir:      t.TempDir(),
	}
}

// TestTheOpeningIdentityComesFromTheSessionDirectory checks the identity a
// session publishes: the mode the opening named, and the session directory the
// session was built with, so a client that did not open it reads where its
// records are.
func TestTheOpeningIdentityComesFromTheSessionDirectory(t *testing.T) {
	opts := liveStateOptions(t)
	s := newTestSession(t, opts, core.WithOpening("durable"))

	got := s.LiveState().Session
	if got.Mode != "durable" {
		t.Fatalf("the identity names the mode %q, want the durable mode the opening named", got.Mode)
	}
	if got.RecordsDir != opts.SessionDir {
		t.Fatalf("the identity names the records directory %q, want the session directory %q", got.RecordsDir, opts.SessionDir)
	}
	if got.WorkingDir != opts.WorkingDir {
		t.Fatalf("the identity names the working directory %q, want %q", got.WorkingDir, opts.WorkingDir)
	}
}

// liveTuple is the set of fields one transaction publishes together.
type liveTuple struct {
	admission string
	phase     string
	level     string
}

// key names the tuple, so a reader can look one up.
func (tt liveTuple) key() string {
	return tt.admission + "/" + tt.phase + "/" + tt.level
}

// tupleOf reads the tuple from a snapshot.
func tupleOf(s core.LiveState) liveTuple {
	out := liveTuple{admission: s.Admission, level: s.Model.Reasoning}
	if s.Run != nil {
		out.phase = s.Run.Phase
	}
	return out
}

// TestALiveTransactionCommitsOneRevision checks that the fields one
// transaction stages reach a reader together, as one revision step.
func TestALiveTransactionCommitsOneRevision(t *testing.T) {
	s := liveStateSession(t)

	base, _ := s.LiveStateChanged()
	if base != 1 {
		t.Fatalf("the baseline revision is %d, want 1", base)
	}

	// Every revision a reader may see, with the tuple it was committed with.
	commits := []liveTuple{
		{admission: "open", phase: "active", level: "low"},
		{admission: "busy", phase: "settling", level: "high"},
		{admission: "open", phase: "pending", level: "off"},
		{admission: "broken", level: ""},
	}
	// The baseline carries the identity and the model the session was built
	// with, so its tuple is the open admission at the session's own level.
	allowed := map[int64]string{base: liveTuple{admission: "open", level: "low"}.key()}
	const rounds = 50
	for i := range rounds {
		for j, tt := range commits {
			allowed[base+int64(i*len(commits)+j)+1] = tt.key()
		}
	}

	stop := make(chan struct{})
	broken := make(chan string, 1)
	var readers sync.WaitGroup
	readers.Add(1)
	go func() {
		defer readers.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			snapshot := s.LiveState()
			want, ok := allowed[snapshot.Rev]
			if !ok {
				select {
				case broken <- fmt.Sprintf("a reader saw revision %d, which no transaction published", snapshot.Rev):
				default:
				}
				return
			}
			if got := tupleOf(snapshot).key(); got != want {
				select {
				case broken <- fmt.Sprintf("a reader saw the tuple %s at revision %d, which was committed as %s", got, snapshot.Rev, want):
				default:
				}
				return
			}
		}
	}()

	for i := range rounds {
		for _, tt := range commits {
			tt := tt
			core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
				// Three owners' fields, staged as three changes: the
				// transaction publishes them together, as one revision.
				stage(func(l *core.LiveState) { l.Admission = tt.admission })
				stage(func(l *core.LiveState) { l.Model.Reasoning = tt.level })
				stage(func(l *core.LiveState) {
					if tt.phase == "" {
						l.Run = nil
						return
					}
					l.Run = &core.LiveRun{ID: "run-1", Phase: tt.phase}
				})
			})
			want := base + int64(i*len(commits)+indexOf(commits, tt)) + 1
			if rev, _ := s.LiveStateChanged(); rev != want {
				close(stop)
				readers.Wait()
				t.Fatalf("the transaction for %+v left the revision at %d, want %d", tt, rev, want)
			}
		}
	}
	close(stop)
	readers.Wait()
	select {
	case msg := <-broken:
		t.Fatal(msg)
	default:
	}
}

// indexOf returns the position of a tuple in the commit list.
func indexOf(tuples []liveTuple, want liveTuple) int {
	for i, tt := range tuples {
		if tt == want {
			return i
		}
	}
	return -1
}

// TestTwoWaitersBothWake checks that one commit wakes every waiter.
func TestTwoWaitersBothWake(t *testing.T) {
	s := liveStateSession(t)

	const waiters = 2
	subscribed := make(chan struct{}, waiters)
	woke := make(chan struct{}, waiters)
	for range waiters {
		go func() {
			_, changed := s.LiveStateChanged()
			subscribed <- struct{}{}
			<-changed
			woke <- struct{}{}
		}()
	}
	for range waiters {
		<-subscribed
	}
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) { l.Admission = "busy" })
	})
	for i := range waiters {
		select {
		case <-woke:
		case <-time.After(10 * time.Second):
			t.Fatalf("waiter %d of %d was not woken by the commit", i+1, waiters)
		}
	}
}

// TestAPublicationBetweenReadAndWaitIsNotLost checks that the revision and the
// channel one read returns are one look at the state.
//
// The seam publishes in the gap between taking the revision and taking the
// channel. A read that takes the two under separate holds comes back with the
// old revision and the channel the publication already replaced, so the waiter
// never learns about the commit it is waiting past.
func TestAPublicationBetweenReadAndWaitIsNotLost(t *testing.T) {
	s := liveStateSession(t)
	base, _ := s.LiveStateChanged()

	var once sync.Once
	restore := core.SetLiveStateReadHook(s, func() {
		once.Do(func() {
			core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
				stage(func(l *core.LiveState) { l.Admission = "busy" })
			})
		})
	})
	defer restore()

	rev, changed := s.LiveStateChanged()
	if rev != base+1 {
		t.Fatalf("the read returned revision %d after the publication at the seam committed %d: the revision and the channel were taken under separate holds", rev, base+1)
	}

	// The channel the read returned is the one a later commit closes, so the
	// waiter is not left on a channel that was already replaced.
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) { l.Admission = "open" })
	})
	select {
	case <-changed:
	case <-time.After(10 * time.Second):
		t.Fatalf("the commit after revision %d never closed the channel the read returned", rev)
	}
}

// TestALiveSnapshotIsACopy checks that a snapshot shares nothing mutable with
// the state it came from.
//
// Every pointer, slice, map and byte field the state has is staged here and
// then changed through the snapshot, so a field the copy forgets fails the
// test rather than handing a reader a handle on what the session published.
func TestALiveSnapshotIsACopy(t *testing.T) {
	s := liveStateSession(t)
	inputTokens, cacheRead, lastInput := 1234, 512, 999
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			l.InterruptedRuns = []string{"run-0"}
			l.Run = &core.LiveRun{ID: "run-1", Phase: "active"}
			l.Asks["ask-1"] = core.LiveAsk{Tool: "echo", Summary: "run it", Class: "write", Deadline: "2026-01-01T00:00:00Z"}
			l.Calls["call-1"] = core.LiveCall{Tool: "echo", Eligible: true, Live: true}
			l.Jobs["job-1"] = core.LiveJob{Tool: "echo", Handle: "call-1", RunID: "run-1", StartedAt: "2026-01-01T00:00:00Z", Status: "running"}
			l.Results["live-1-ji1"] = core.LiveResult{OriginKind: "job", Origin: "job-1", State: "queued"}
			l.Feeds["greeter"] = core.LiveFeed{
				Name:     "greeter",
				Scope:    map[string]string{"room": "lobby"},
				Kind:     "state",
				Target:   []string{"view"},
				Status:   "running",
				Attempt:  1,
				Value:    json.RawMessage(`{"count":3}`),
				ValueRev: 1,
				ValueAt:  "2026-01-01T00:00:00Z",
			}
			l.Asides = append(l.Asides, core.LiveAside{})
			l.Context.InputTokens = &inputTokens
			l.LastRequest = &core.LiveLastRequest{Input: &lastInput, CacheRead: &cacheRead}
			l.Compaction = &core.LiveCompaction{At: "2026-01-01T00:00:00Z", Strategy: "summary", TokensBefore: 6000, TokensAfter: 900}
		})
	})

	first := s.LiveState()

	// Every kind of mutable value a snapshot holds is changed here: a pointer's
	// value at the top, in a nested struct and in the last request's report, a
	// slice, a map's row, a map's key, a nested map, a nested slice, the bytes
	// of a JSON value, and the lists.
	first.InterruptedRuns[0] = "changed"
	first.Run.Phase = "changed"
	first.Asks["ask-1"] = core.LiveAsk{Tool: "changed"}
	first.Asks["ask-2"] = core.LiveAsk{Tool: "added"}
	first.Calls["call-1"] = core.LiveCall{Tool: "changed"}
	first.Calls["call-2"] = core.LiveCall{Tool: "added"}
	first.Jobs["job-1"] = core.LiveJob{Tool: "changed"}
	first.Jobs["job-2"] = core.LiveJob{Tool: "added"}
	first.Results["live-1-ji1"] = core.LiveResult{OriginKind: "feed", Origin: "changed", State: "dropped"}
	first.Results["live-1-ji2"] = core.LiveResult{OriginKind: "job", Origin: "added", State: "queued"}
	feed := first.Feeds["greeter"]
	feed.Scope["room"] = "changed"
	feed.Target[0] = "model"
	feed.Value[0] = 'X'
	first.Feeds["greeter"] = feed
	first.Feeds["added"] = core.LiveFeed{Name: "added"}
	delete(first.Feeds, "greeter")
	first.Model.ReasoningLevels[0] = "changed"
	first.Asides = append(first.Asides, core.LiveAside{})
	*first.Context.InputTokens = 9999
	*first.LastRequest.Input = 9999
	*first.LastRequest.CacheRead = 9999
	*first.Compaction = core.LiveCompaction{Strategy: "changed"}

	second := s.LiveState()
	if got := second.InterruptedRuns; len(got) != 1 || got[0] != "run-0" {
		t.Fatalf("the interrupted runs are %v after the snapshot was changed, want the staged [run-0]", got)
	}
	if second.Run == nil || second.Run.Phase != "active" {
		t.Fatalf("the run is %+v after the snapshot was changed, want the staged active run", second.Run)
	}
	if ask, ok := second.Asks["ask-1"]; !ok || ask.Tool != "echo" {
		t.Fatalf("the ask is %+v after the snapshot was changed, want the staged echo ask", ask)
	}
	if _, ok := second.Asks["ask-2"]; ok {
		t.Fatalf("an ask key the snapshot added reached the state")
	}
	if call, ok := second.Calls["call-1"]; !ok || call.Tool != "echo" {
		t.Fatalf("the call is %+v after the snapshot was changed, want the staged echo call", call)
	}
	if _, ok := second.Calls["call-2"]; ok {
		t.Fatalf("a call key the snapshot added reached the state")
	}
	if job, ok := second.Jobs["job-1"]; !ok || job.Tool != "echo" {
		t.Fatalf("the job is %+v after the snapshot was changed, want the staged echo job", job)
	}
	if _, ok := second.Jobs["job-2"]; ok {
		t.Fatalf("a job key the snapshot added reached the state")
	}
	if row, ok := second.Results["live-1-ji1"]; !ok || row.Origin != "job-1" || row.State != "queued" {
		t.Fatalf("the result is %+v after the snapshot was changed, want the staged queued job-1 row", row)
	}
	if _, ok := second.Results["live-1-ji2"]; ok {
		t.Fatalf("a result key the snapshot added reached the state")
	}
	got, ok := second.Feeds["greeter"]
	if !ok {
		t.Fatalf("a feed row the snapshot deleted left the state")
	}
	if _, ok := second.Feeds["added"]; ok {
		t.Fatalf("a feed key the snapshot added reached the state")
	}
	if got.Scope["room"] != "lobby" {
		t.Fatalf("the feed's scope value is %q after the snapshot was changed, want lobby", got.Scope["room"])
	}
	if len(got.Target) != 1 || got.Target[0] != "view" {
		t.Fatalf("the feed's target is %v after the snapshot was changed, want [view]", got.Target)
	}
	if string(got.Value) != `{"count":3}` {
		t.Fatalf("the feed's value is %s after the snapshot was changed, want the staged value", got.Value)
	}
	if levels := second.Model.ReasoningLevels; len(levels) != 3 || levels[0] != "off" {
		t.Fatalf("the reasoning levels are %v after the snapshot was changed, want the model's own", levels)
	}
	if len(second.Asides) != 1 {
		t.Fatalf("the asides hold %d rows after the snapshot was changed, want the staged one", len(second.Asides))
	}
	if second.Context.InputTokens == nil || *second.Context.InputTokens != 1234 {
		t.Fatalf("the context's input tokens are %v after the snapshot was changed, want the reported 1234", second.Context.InputTokens)
	}
	if second.LastRequest == nil || second.LastRequest.Input == nil || *second.LastRequest.Input != 999 {
		t.Fatalf("the last request's input is %+v after the snapshot was changed, want the reported 999", second.LastRequest)
	}
	if second.LastRequest.CacheRead == nil || *second.LastRequest.CacheRead != 512 {
		t.Fatalf("the last request's cache read is %v after the snapshot was changed, want the reported 512", second.LastRequest.CacheRead)
	}
	if second.Compaction == nil || second.Compaction.Strategy != "summary" {
		t.Fatalf("the compaction is %+v after the snapshot was changed, want the staged summary", second.Compaction)
	}
}

// TestTheExampleSnapshotMatchesProduction checks that a snapshot the session
// actually produces encodes with the shape testdata/livestate/example.json
// documents.
func TestTheExampleSnapshotMatchesProduction(t *testing.T) {
	s := liveStateSession(t, core.WithOpening("durable"))
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			l.Admission = "busy"
			l.Run = &core.LiveRun{ID: "run-1", Phase: "active"}
			l.InterruptedRuns = []string{"run-0"}
			l.Asks["ask-1"] = core.LiveAsk{Tool: "echo", Summary: "run it", Class: "write", Deadline: "2026-01-01T00:00:00Z"}
			l.Calls["call-1"] = core.LiveCall{Tool: "echo", Eligible: true, Live: true}
			l.Jobs["job-1"] = core.LiveJob{Tool: "echo", Handle: "call-1", RunID: "run-1", StartedAt: "2026-01-01T00:00:00Z", Status: "running"}
			l.Results["live-1-ji1"] = core.LiveResult{OriginKind: "job", Origin: "job-1", State: "delivered"}
			l.Feeds["greeter"] = core.LiveFeed{
				Name:      "greeter",
				Scope:     map[string]string{"room": "lobby"},
				Kind:      "state",
				Target:    []string{"view"},
				Status:    "restarting",
				Attempt:   2,
				RestartAt: "2026-01-01T00:00:02Z",
				LastError: "the feed's line carried no data",
				Value:     json.RawMessage(`{"count":3}`),
				ValueRev:  4,
				ValueAt:   "2026-01-01T00:00:01Z",
			}
			// A feed the session has no value slot for carries the reason its
			// value is refused, and no value.
			l.Feeds["weather"] = core.LiveFeed{
				Name:         "weather",
				Kind:         "state",
				Target:       []string{"view"},
				Status:       "running",
				Attempt:      1,
				ValueRefused: "the session carries at most 16 state feed values",
			}
			inputTokens, cacheRead := 1234, 512
			l.Context.InputTokens = &inputTokens
			l.Context.Estimated = true
			l.Usage = core.LiveUsage{Input: 4321, Output: 765, CacheRead: 2100}
			l.LastRequest = &core.LiveLastRequest{Input: &inputTokens, CacheRead: &cacheRead}
			l.Compaction = &core.LiveCompaction{At: "2026-01-01T00:00:00Z", Strategy: "summary", TokensBefore: 6000, TokensAfter: 900}
		})
	})

	// The baseline is the session's own identity, published before anything
	// can emit an event.
	snapshot := s.LiveState()
	if snapshot.Session.ID != "live-1" || snapshot.Session.Mode != "durable" || snapshot.Session.RecordsDir == "" || snapshot.Session.WorkingDir == "" {
		t.Fatalf("the session's identity is %+v, want the opening's own", snapshot.Session)
	}

	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("encoding the snapshot: %v", err)
	}
	var produced any
	if err := json.Unmarshal(encoded, &produced); err != nil {
		t.Fatalf("decoding the snapshot: %v", err)
	}
	fixture, err := os.ReadFile("testdata/livestate/example.json")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	var want any
	if err := json.Unmarshal(fixture, &want); err != nil {
		t.Fatalf("decoding the fixture: %v", err)
	}
	checkShape(t, "state", want, produced)
}

// checkShape fails for every key the two documents do not share, or that one
// of them carries where the other carries a different shape.
//
// The values are the session's own, so only the keys and the shape they hang
// from are compared.
func checkShape(t *testing.T, path string, want, got any) {
	t.Helper()
	switch want := want.(type) {
	case map[string]any:
		got, ok := got.(map[string]any)
		if !ok {
			t.Errorf("%s is %T in the fixture and %T in the snapshot", path, want, got)
			return
		}
		for key, wantValue := range want {
			gotValue, ok := got[key]
			if !ok {
				t.Errorf("%s is missing the key %q in the snapshot", path, key)
				continue
			}
			checkShape(t, path+"."+key, wantValue, gotValue)
		}
		for key := range got {
			if _, ok := want[key]; !ok {
				t.Errorf("%s carries the key %q, which the fixture does not document", path, key)
			}
		}
	case []any:
		got, ok := got.([]any)
		if !ok {
			t.Errorf("%s is an array in the fixture and %T in the snapshot", path, got)
			return
		}
		if len(want) != len(got) {
			t.Errorf("%s holds %d rows in the fixture and %d in the snapshot", path, len(want), len(got))
			return
		}
		for i := range want {
			checkShape(t, fmt.Sprintf("%s[%d]", path, i), want[i], got[i])
		}
	}
}

// TestAnOversizedLiveStateBecomesASummary checks the bounds: what a row's
// strings may hold, how many rows a collection keeps, and the summary a state
// too large to encode falls back to.
func TestAnOversizedLiveStateBecomesASummary(t *testing.T) {
	s := liveStateSession(t)

	// The bounds of a row's strings.
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			l.Asks["ask-1"] = core.LiveAsk{
				Tool:     strings.Repeat("é", 600),
				Summary:  strings.Repeat("s", 4000),
				Class:    "write",
				Deadline: "2026-01-01T00:00:00Z",
			}
			l.Calls["call-1"] = core.LiveCall{Tool: strings.Repeat("c", 600), Eligible: true}
			l.Results["live-1-early"] = core.LiveResult{OriginKind: "job", Origin: strings.Repeat("o", 600), State: "queued"}
		})
	})
	snapshot := s.LiveState()
	ask := snapshot.Asks["ask-1"]
	if len(ask.Summary) > 1024 {
		t.Errorf("the ask's summary is %d bytes, want at most 1024", len(ask.Summary))
	}
	if !strings.HasSuffix(ask.Summary, "…") {
		t.Errorf("the ask's summary was not marked as cut: %q", ask.Summary[len(ask.Summary)-8:])
	}
	if !utf8.ValidString(ask.Tool) || len(ask.Tool) > 256 {
		t.Errorf("the ask's tool name is %d bytes and valid=%v, want a valid UTF-8 string of at most 256 bytes", len(ask.Tool), utf8.ValidString(ask.Tool))
	}
	if got := snapshot.Calls["call-1"].Tool; len(got) > 256 {
		t.Errorf("the call's tool name is %d bytes, want at most 256", len(got))
	}
	if got := snapshot.Results["live-1-early"].Origin; len(got) > 256 {
		t.Errorf("the result's origin is %d bytes, want at most 256", len(got))
	}

	// The result collection keeps at most 32 finished rows, and keeps every
	// row that is still in flight.
	stageResults := func(first, finished int) {
		core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
			stage(func(l *core.LiveState) {
				for i := first; i < first+finished; i++ {
					l.Results[fmt.Sprintf("live-1-ji%d", i)] = core.LiveResult{OriginKind: "job", Origin: "job-1", State: "delivered"}
				}
			})
		})
	}
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			for i := range 5 {
				l.Results[fmt.Sprintf("live-1-jq%d", i)] = core.LiveResult{OriginKind: "job", Origin: "job-2", State: "queued"}
			}
		})
	})
	stageResults(2, 40)
	snapshot = s.LiveState()
	if got := countResults(snapshot, "delivered", "dropped"); got != 32 {
		t.Fatalf("the result collection kept %d finished rows, want 32", got)
	}
	// The five queued rows and the one row the string bound staged above:
	// a row that is still in flight is never dropped.
	if got := countResults(snapshot, "queued", "held", "delivering"); got != 6 {
		t.Fatalf("the result collection kept %d in-flight rows, want 6", got)
	}
	if snapshot.ResultsTruncated != 8 {
		t.Fatalf("the result collection dropped %d rows, want 8", snapshot.ResultsTruncated)
	}
	stageResults(42, 1)
	snapshot = s.LiveState()
	if got := countResults(snapshot, "delivered", "dropped"); got != 32 {
		t.Fatalf("the result collection kept %d finished rows after one more finished, want 32", got)
	}
	if snapshot.ResultsTruncated != 9 {
		t.Fatalf("the result collection dropped %d rows after one more finished, want 9", snapshot.ResultsTruncated)
	}

	// The bound takes no value away: a state feed's value is refused where it
	// is staged, so the bound's own pass keeps every value it is given.
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			for i := range 20 {
				l.Feeds[fmt.Sprintf("feed-%02d", i)] = core.LiveFeed{
					Name:     fmt.Sprintf("feed-%02d", i),
					Kind:     "state",
					Target:   []string{"view"},
					Status:   "running",
					Attempt:  1,
					Value:    json.RawMessage(`{"n":1}`),
					ValueRev: 1,
					ValueAt:  "2026-01-01T00:00:00Z",
				}
			}
		})
	})
	snapshot = s.LiveState()
	if got := countValuedFeeds(snapshot); got != 20 {
		t.Fatalf("the feed collection carries %d values, want the 20 staged: the bound took one away", got)
	}
	if len(snapshot.Feeds) != 20 {
		t.Fatalf("the feed collection holds %d rows, want the 20 staged", len(snapshot.Feeds))
	}
	if snapshot.FeedsTruncated != 0 {
		t.Fatalf("feeds_truncated is %d, want 0: the bound refused no value", snapshot.FeedsTruncated)
	}

	// A value over the bound is refused where it is staged, not trimmed.
	oversized := json.RawMessage(`"` + strings.Repeat("v", 64<<10) + `"`)
	if err := core.StageLiveFeedValue(s, "feed-19", oversized, 2, "2026-01-01T00:00:05Z"); err == nil {
		t.Fatalf("a state feed's value over 64 KiB was accepted")
	}
	if got := s.LiveState().Feeds["feed-19"].ValueRev; got != 1 {
		t.Fatalf("the refused value left the feed at revision %d, want the 1 it had", got)
	}

	// A state that fits stays whole, and one that does not becomes the summary.
	full := s.LiveState()
	encoded, err := json.Marshal(full)
	if err != nil {
		t.Fatalf("encoding the snapshot: %v", err)
	}
	if fitted, ok := full.Fit(len(encoded)); !ok {
		t.Fatalf("a state of %d bytes did not fit the %d-byte budget", len(encoded), len(encoded))
	} else if fitted.Truncated || fitted.Rev != full.Rev {
		t.Fatalf("the state that fit came back as the summary form: truncated=%v rev=%d", fitted.Truncated, fitted.Rev)
	}

	fitted, ok := full.Fit(len(encoded) - 1)
	if !ok {
		t.Fatalf("the summary of a %d-byte state did not fit the %d-byte budget", len(encoded), len(encoded)-1)
	}
	if !fitted.Truncated {
		t.Fatalf("the summary form is not marked truncated")
	}
	if fitted.Rev != full.Rev || fitted.Session.ID != full.Session.ID || fitted.Context.Limit != full.Context.Limit {
		t.Fatalf("the summary lost the identity it carries: %+v", fitted)
	}
	if _, ok := fitted.Counts["results"]; !ok {
		t.Fatalf("the summary carries no count of the results: %v", fitted.Counts)
	}
	if fitted.Counts["feeds"] != 20 {
		t.Fatalf("the summary counts %d feeds, want 20", fitted.Counts["feeds"])
	}
	summaryJSON, err := json.Marshal(fitted)
	if err != nil {
		t.Fatalf("encoding the summary: %v", err)
	}
	var summary map[string]any
	if err := json.Unmarshal(summaryJSON, &summary); err != nil {
		t.Fatalf("decoding the summary: %v", err)
	}
	for _, key := range []string{"session", "admission", "model", "context", "rev", "counts", "truncated"} {
		if _, ok := summary[key]; !ok {
			t.Errorf("the summary carries no %q", key)
		}
	}
	for _, key := range []string{"results", "feeds", "asks", "calls", "jobs"} {
		if _, ok := summary[key]; ok {
			t.Errorf("the summary carries the %q collection", key)
		}
	}
	if got, ok := summary["truncated"].(bool); !ok || !got {
		t.Errorf("the summary's truncated is %v, want true", summary["truncated"])
	}
}

// TestTheFitMeasuresEachFormItReturns checks that a state fits a budget by
// getting smaller, not by being handed on over the budget.
//
// The identity and the model's level list are long here, so the three forms
// differ by a wide margin and each has a budget of its own: the full state
// fits its own encoding, the summary fits one byte less, and the minimal form
// fits one byte less than the summary. Below the minimal form's own encoding
// nothing fits, and Fit says so rather than returning a form it did not
// measure.
func TestTheFitMeasuresEachFormItReturns(t *testing.T) {
	levels := make([]string, 0, 120)
	for i := range 120 {
		levels = append(levels, fmt.Sprintf("level-%03d-%s", i, strings.Repeat("l", 120)))
	}
	opts := liveStateOptions(t)
	opts.SessionID = "live-" + strings.Repeat("i", 200)
	opts.Model = core.ModelInfo{
		Name:            "vendor/" + strings.Repeat("model", 60),
		ModelID:         "vendor/model",
		ContextLimit:    8192,
		InputLimit:      4096,
		MaxOutput:       2048,
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: "reasoning_effort"},
		ReasoningLevels: levels,
	}
	s := newTestSession(t, opts)
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			l.Session.Mode = "durable"
			l.Session.WorkingDir = strings.Repeat("w", 300)
			l.Session.RecordsDir = strings.Repeat("r", 300)
			l.Run = &core.LiveRun{ID: "run-1", Phase: "active"}
			l.Asks["ask-1"] = core.LiveAsk{Tool: "echo", Summary: strings.Repeat("s", 900), Class: "write"}
			l.Calls["call-1"] = core.LiveCall{Tool: "echo", Eligible: true}
			l.Feeds["greeter"] = core.LiveFeed{Name: "greeter", Kind: "state", Target: []string{"view"}, Status: "running"}
		})
	})

	full := s.LiveState()
	fullLen := encodedLen(t, full)
	fitted, ok := full.Fit(fullLen)
	checkFitForm(t, "the full state at its own encoding", fitted, ok, fullLen, "full")

	summary, ok := full.Fit(fullLen - 1)
	checkFitForm(t, "the summary below the full state", summary, ok, fullLen-1, "summary")
	if len(summary.Model.ReasoningLevels) != 0 {
		t.Fatalf("the summary carries the model's %d levels, want the model without them", len(summary.Model.ReasoningLevels))
	}
	if summary.Model.Chat != full.Model.Chat {
		t.Fatalf("the summary names a %d-byte chat model, want the state's own", len(summary.Model.Chat))
	}

	var summaryDoc struct {
		Model map[string]json.RawMessage `json:"model"`
	}
	if err := json.Unmarshal(encodedLive(t, summary), &summaryDoc); err != nil {
		t.Fatalf("decoding the summary: %v", err)
	}
	if _, ok := summaryDoc.Model["reasoning_levels"]; ok {
		t.Fatalf("the summary encodes the model's reasoning levels, want the model without them")
	}

	summaryLen := encodedLen(t, summary)
	minimal, ok := full.Fit(summaryLen - 1)
	checkFitForm(t, "the minimal form below the summary", minimal, ok, summaryLen-1, "minimal")
	if minimal.Session.ID != full.Session.ID {
		t.Fatalf("the minimal form names the session %q, want the state's %q", minimal.Session.ID, full.Session.ID)
	}
	var minimalDoc struct {
		Session map[string]json.RawMessage `json:"session"`
	}
	if err := json.Unmarshal(encodedLive(t, minimal), &minimalDoc); err != nil {
		t.Fatalf("decoding the minimal form: %v", err)
	}
	if len(minimalDoc.Session) != 1 {
		t.Fatalf("the minimal session carries %d fields, want only the id", len(minimalDoc.Session))
	}
	if _, ok := minimalDoc.Session["id"]; !ok {
		t.Fatalf("the minimal session carries no id")
	}

	minimalLen := encodedLen(t, minimal)
	refused, ok := full.Fit(minimalLen - 1)
	if ok {
		t.Fatalf("a state whose minimal form is %d bytes fitted the %d-byte budget", minimalLen, minimalLen-1)
	}
	if got := fittedForm(refused); got != "minimal" {
		t.Fatalf("the refusal returned the %s form, want the minimal form", got)
	}
	if refused.Session.ID != full.Session.ID {
		t.Fatalf("the refused minimal form cut the session id to %q, want the state's %q", refused.Session.ID, full.Session.ID)
	}
}

// checkFitForm fails unless Fit returned the named form within the budget.
func checkFitForm(t *testing.T, name string, got core.LiveState, ok bool, budget int, want string) {
	t.Helper()
	if !ok {
		t.Errorf("%s: Fit(%d) reported that nothing fits", name, budget)
		return
	}
	if form := fittedForm(got); form != want {
		t.Errorf("%s: Fit(%d) returned the %s form, want the %s form", name, budget, form, want)
	}
	if size := encodedLen(t, got); size > budget {
		t.Errorf("%s: Fit(%d) returned %d bytes, which is over the budget", name, budget, size)
	}
}

// fittedForm names the form a fitted state carries, from what a reader of the
// state can see: the full state carries its rows, the summary carries a count
// of them, and the minimal form carries neither. A state with no mode and no
// model name is the minimal form, because the summary carries both.
func fittedForm(s core.LiveState) string {
	switch {
	case !s.Truncated:
		return "full"
	case s.Counts != nil:
		return "summary"
	case s.Session.Mode == "" && s.Model.Chat == "":
		return "minimal"
	default:
		return "unrecorded"
	}
}

// encodedLen returns the length of the state's JSON encoding.
func encodedLen(t *testing.T, s core.LiveState) int {
	t.Helper()
	return len(encodedLive(t, s))
}

// encodedLive returns the state's JSON encoding.
func encodedLive(t *testing.T, s core.LiveState) []byte {
	t.Helper()
	encoded, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("encoding the live state: %v", err)
	}
	return encoded
}

// TestTheResultBoundKeepsTheNewestRows pins which finished result rows the
// bound keeps: the newest by arrival, so the rows a client just watched finish
// are the ones it can still see.
//
// The two rows that sort after every other arrive first here, so a bound that
// kept the sorted order rather than the arrival order drops the wrong rows.
func TestTheResultBoundKeepsTheNewestRows(t *testing.T) {
	s := liveStateSession(t)

	stageFinishedWith := func(state string, ids ...string) {
		core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
			stage(func(l *core.LiveState) {
				for _, id := range ids {
					l.Results[id] = core.LiveResult{OriginKind: "job", Origin: "job-1", State: state}
				}
			})
		})
	}
	stageFinished := func(ids ...string) { stageFinishedWith("delivered", ids...) }
	// The first commit's two rows sort last and arrive first, and the second
	// commit brings the rest in id order.
	stageFinished("live-1-ji40", "live-1-ji41")
	rest := make([]string, 0, 39)
	for i := 1; i <= 39; i++ {
		rest = append(rest, fmt.Sprintf("live-1-ji%02d", i))
	}
	stageFinished(rest...)

	// One more finish drops the oldest row of all: the first one to arrive.
	stageFinished("live-1-ji42")

	snapshot := s.LiveState()
	// 42 finished rows arrived and the newest 32 stay: the 31 that arrived in
	// id order from ji09, and the one that arrived last.
	want := map[string]bool{"live-1-ji42": true}
	for i := 9; i <= 39; i++ {
		want[fmt.Sprintf("live-1-ji%02d", i)] = true
	}
	if len(snapshot.Results) != len(want) {
		t.Fatalf("the result collection kept %d rows, want the %d newest", len(snapshot.Results), len(want))
	}
	for id := range want {
		if _, ok := snapshot.Results[id]; !ok {
			t.Errorf("the result collection dropped %q, which arrived among the newest", id)
		}
	}
	for id := range snapshot.Results {
		if !want[id] {
			t.Errorf("the result collection kept %q, which is older than the newest 32", id)
		}
	}
	if snapshot.ResultsTruncated != 10 {
		t.Fatalf("the result collection reports %d dropped rows, want 10", snapshot.ResultsTruncated)
	}

	// A recorded result is finished work too: its delivery completed durably
	// after the run was sealed, so the row retires with the delivered and
	// dropped ones instead of staying for the session's life.
	stageFinishedWith("recorded", "live-1-ji43")
	snapshot = s.LiveState()
	if got := countResults(snapshot, "recorded"); got != 1 {
		t.Fatalf("the result collection kept %d recorded rows, want the one that finished last", got)
	}
	if len(snapshot.Results) != 32 {
		t.Fatalf("the result collection kept %d rows, want the newest 32", len(snapshot.Results))
	}
	if _, ok := snapshot.Results["live-1-ji43"]; !ok {
		t.Fatalf("the result collection dropped the recorded row that arrived last")
	}
	if snapshot.ResultsTruncated != 11 {
		t.Fatalf("the result collection reports %d dropped rows, want 11", snapshot.ResultsTruncated)
	}
}

// liveValueBound is how many bytes a state feed's value may occupy, as the
// live state's bound defines it.
const liveValueBound = 64 << 10

// liveValueSlots is how many state feeds the session carries a value for, as
// the live state's bound defines it.
const liveValueSlots = 16

// liveStateCostSlack is how many allocations a measurement of a staging call
// may differ by and still be the same cost: another goroutine of the process
// may allocate while the call runs, and the count is the process's.
const liveStateCostSlack = 4

// stageStateFeed stages one running state feed's row, so a test has a row for
// a value to land in.
func stageStateFeed(s *core.Session, id string) {
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			l.Feeds[id] = core.LiveFeed{
				Name:    id,
				Kind:    "state",
				Target:  []string{"view"},
				Status:  "running",
				Attempt: 1,
			}
		})
	})
}

// TestAStagedFeedValueIsCopiedWhenItIsStaged checks that the bytes a feed
// stages are the bytes the state publishes.
//
// A feed reuses its buffer as soon as the call returns, so the state has to
// take the value at the call rather than read the feed's buffer at the commit.
func TestAStagedFeedValueIsCopiedWhenItIsStaged(t *testing.T) {
	s := liveStateSession(t)
	stageStateFeed(s, "greeter")
	base, _ := s.LiveStateChanged()

	// A value of exactly the bound is one a feed may send.
	value := json.RawMessage(`"` + strings.Repeat("v", liveValueBound-2) + `"`)
	want := string(value)
	if err := core.StageLiveFeedValue(s, "greeter", value, 3, "2026-01-01T00:00:03Z"); err != nil {
		t.Fatalf("staging a value of exactly the bound: %v", err)
	}
	if rev, _ := s.LiveStateChanged(); rev != base+1 {
		t.Fatalf("the staged value left the revision at %d, want the one step to %d", rev, base+1)
	}
	// The feed writes its next line into the same buffer.
	copy(value[1:], "XXXX")
	row := s.LiveState().Feeds["greeter"]
	if string(row.Value) != want {
		t.Fatalf("the published value is %d bytes and starts %.8q, want the %d bytes the feed staged", len(row.Value), string(row.Value[:8]), len(want))
	}
	if row.ValueRev != 3 || row.ValueAt != "2026-01-01T00:00:03Z" {
		t.Fatalf("the value carries revision %d at %q, want revision 3 at the staged time", row.ValueRev, row.ValueAt)
	}
}

// TestAStateFeedValueOverTheBoundIsRefused checks that a value one byte over
// the bound is the feed's fault, and leaves the feed's own value alone.
func TestAStateFeedValueOverTheBoundIsRefused(t *testing.T) {
	s := liveStateSession(t)
	stageStateFeed(s, "greeter")
	if err := core.StageLiveFeedValue(s, "greeter", json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z"); err != nil {
		t.Fatalf("staging the feed's first value: %v", err)
	}

	over := json.RawMessage(`"` + strings.Repeat("v", liveValueBound-1) + `"`)
	if err := core.StageLiveFeedValue(s, "greeter", over, 2, "2026-01-01T00:00:02Z"); err == nil {
		t.Fatalf("a value of %d bytes, one over the bound, was accepted", len(over))
	}
	row := s.LiveState().Feeds["greeter"]
	if row.ValueRev != 1 || string(row.Value) != `{"n":1}` {
		t.Fatalf("the refused value left the feed at revision %d carrying %s, want the first value", row.ValueRev, row.Value)
	}
}

// TestAStateFeedValueForAnUnknownFeedIsDropped checks that a value lands only
// in a row the state carries: a feed the session did not publish has nothing
// to show a value in, and the drop is not a publication.
func TestAStateFeedValueForAnUnknownFeedIsDropped(t *testing.T) {
	s := liveStateSession(t)
	base, _ := s.LiveStateChanged()

	if err := core.StageLiveFeedValue(s, "nobody", json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z"); err != nil {
		t.Fatalf("staging a value for a feed the state does not carry: %v", err)
	}
	if rev, _ := s.LiveStateChanged(); rev != base {
		t.Fatalf("the dropped value took revision %d, want the state to stay at %d", rev, base)
	}
	if _, ok := s.LiveState().Feeds["nobody"]; ok {
		t.Fatalf("the dropped value published a row for the unknown feed")
	}
}

// TestAStateFeedValueThatIsNotJSONIsRefused checks that a value the state
// cannot hand on to a view is refused where it is staged, rather than
// published as bytes no reader can read.
func TestAStateFeedValueThatIsNotJSONIsRefused(t *testing.T) {
	s := liveStateSession(t)
	stageStateFeed(s, "greeter")

	err := core.StageLiveFeedValue(s, "greeter", json.RawMessage(`{"n":`), 1, "2026-01-01T00:00:01Z")
	if err == nil {
		t.Fatalf("a value that is not JSON was accepted")
	}
	if !strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("the refusal reads %q, want it to name the invalid JSON", err)
	}
	if row := s.LiveState().Feeds["greeter"]; len(row.Value) != 0 || row.ValueRev != 0 {
		t.Fatalf("the refused value left the feed carrying %s at revision %d", row.Value, row.ValueRev)
	}

	// Bytes that are not UTF-8 are valid JSON syntax, so the syntax check alone
	// accepts them; a view decoding the value reads replacement characters
	// where the feed wrote whatever it wrote.
	err = core.StageLiveFeedValue(s, "greeter", json.RawMessage("\"\xff\""), 1, "2026-01-01T00:00:01Z")
	if err == nil {
		t.Fatalf("a value that is not valid UTF-8 was accepted")
	}
	if !strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("the refusal reads %q, want it to name the invalid JSON", err)
	}
	if row := s.LiveState().Feeds["greeter"]; len(row.Value) != 0 || row.ValueRev != 0 {
		t.Fatalf("the refused value left the feed carrying %s at revision %d", row.Value, row.ValueRev)
	}
}

// TestTheSeventeenthStateFeedKeepsNoValue checks the value bound: a session
// carries values for at most 16 state feeds, a feed that asks for a value late
// is refused with the reason in its own row, and feeds_truncated is how many
// feeds are refused now rather than how many ever were.
func TestTheSeventeenthStateFeedKeepsNoValue(t *testing.T) {
	s := liveStateSession(t)
	const refusedMessage = "the session carries at most 16 state feed values"

	stageStateFeed(s, "feed-18")
	for i := range 18 {
		stageStateFeed(s, fmt.Sprintf("feed-%02d", i))
	}
	// Sixteen feeds take the values, one after the other.
	for i := range 16 {
		id := fmt.Sprintf("feed-%02d", i)
		if err := core.StageLiveFeedValue(s, id, json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z"); err != nil {
			t.Fatalf("staging the value of the %dth feed: %v", i+1, err)
		}
	}

	// The seventeenth feed asks for a value the session cannot carry. Its row
	// already carries a fault, which the refusal must leave alone: a refused
	// value is not the feed's status.
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			row := l.Feeds["feed-16"]
			row.LastError = "the feed's line carried no data"
			l.Feeds["feed-16"] = row
		})
	})
	err := core.StageLiveFeedValue(s, "feed-16", json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z")
	if err == nil {
		t.Fatalf("the seventeenth state feed's value was accepted")
	}
	snapshot := s.LiveState()
	if got := countValuedFeeds(snapshot); got != 16 {
		t.Fatalf("the state carries %d values, want 16", got)
	}
	row := snapshot.Feeds["feed-16"]
	if len(row.Value) != 0 || row.ValueRev != 0 {
		t.Fatalf("the refused feed carries %s at revision %d, want no value", row.Value, row.ValueRev)
	}
	if row.ValueRefused != refusedMessage {
		t.Fatalf("the refused feed's row says %q, want %q", row.ValueRefused, refusedMessage)
	}
	if row.LastError != "the feed's line carried no data" {
		t.Fatalf("the refused value left the feed's last error %q, want the fault it carried", row.LastError)
	}
	if snapshot.FeedsTruncated != 1 {
		t.Fatalf("feeds_truncated is %d after one refusal, want 1", snapshot.FeedsTruncated)
	}

	// The row already says why its value is refused, so a later refused value
	// changes nothing and is no revision: the caller still learns its value
	// was not taken.
	rev, _ := s.LiveStateChanged()
	if err := core.StageLiveFeedValue(s, "feed-16", json.RawMessage(`{"n":2}`), 2, "2026-01-01T00:00:02Z"); err == nil {
		t.Fatalf("a later value for an already refused feed was accepted")
	}
	if now, _ := s.LiveStateChanged(); now != rev {
		t.Fatalf("the second refusal published revision %d, want the %d it found", now, rev)
	}

	// A feed that already holds a value keeps its slot on an update.
	if err := core.StageLiveFeedValue(s, "feed-00", json.RawMessage(`{"n":2}`), 2, "2026-01-01T00:00:02Z"); err != nil {
		t.Fatalf("updating a feed that already carries a value: %v", err)
	}
	snapshot = s.LiveState()
	if row := snapshot.Feeds["feed-00"]; row.ValueRev != 2 || string(row.Value) != `{"n":2}` {
		t.Fatalf("the updated feed carries %s at revision %d, want the second value at revision 2", row.Value, row.ValueRev)
	}
	if got := countValuedFeeds(snapshot); got != 16 {
		t.Fatalf("the state carries %d values after an update, want 16", got)
	}
	if snapshot.FeedsTruncated != 1 {
		t.Fatalf("feeds_truncated is %d after an update, want 1", snapshot.FeedsTruncated)
	}

	// An eighteenth feed is refused too, and the count follows what is
	// refused now: two feeds, not two refusals.
	if err := core.StageLiveFeedValue(s, "feed-17", json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z"); err == nil {
		t.Fatalf("the eighteenth state feed's value was accepted")
	}
	if got := s.LiveState().FeedsTruncated; got != 2 {
		t.Fatalf("feeds_truncated is %d with two refused feeds, want 2", got)
	}

	// A refused row that leaves the state stops counting.
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			delete(l.Feeds, "feed-16")
			delete(l.Feeds, "feed-17")
		})
	})
	if got := s.LiveState().FeedsTruncated; got != 0 {
		t.Fatalf("feeds_truncated is %d after both refused feeds left, want 0", got)
	}

	// A value refused while the session is full is taken once a valued feed's
	// row leaves: the slot a feed holds is the feed's, not the value's. The
	// feed's own status is the status owner's: neither the refusal nor the
	// value taken later touches its last error.
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			row := l.Feeds["feed-18"]
			row.LastError = "the feed's line carried no data"
			l.Feeds["feed-18"] = row
		})
	})
	if err := core.StageLiveFeedValue(s, "feed-18", json.RawMessage(`{"n":3}`), 1, "2026-01-01T00:00:03Z"); err == nil {
		t.Fatalf("a value for a feed of a full session was accepted")
	}
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) { delete(l.Feeds, "feed-00") })
	})
	if got := s.LiveState().FeedsTruncated; got != 1 {
		t.Fatalf("feeds_truncated is %d after a valued feed's row left, want the 1 refused feed", got)
	}
	if err := core.StageLiveFeedValue(s, "feed-18", json.RawMessage(`{"n":3}`), 1, "2026-01-01T00:00:03Z"); err != nil {
		t.Fatalf("staging the refused value again once a slot was free: %v", err)
	}
	snapshot = s.LiveState()
	row = snapshot.Feeds["feed-18"]
	if string(row.Value) != `{"n":3}` || row.ValueRev != 1 {
		t.Fatalf("the feed carries %s at revision %d after its value was taken, want the third value at revision 1", row.Value, row.ValueRev)
	}
	if row.ValueRefused != "" {
		t.Fatalf("the feed still says %q after its value was taken, want no refusal", row.ValueRefused)
	}
	if row.LastError != "the feed's line carried no data" {
		t.Fatalf("the taken value left the feed's last error %q, want the fault it carried", row.LastError)
	}
	if snapshot.FeedsTruncated != 0 {
		t.Fatalf("feeds_truncated is %d after the refused value was taken, want 0", snapshot.FeedsTruncated)
	}
}

// TestAValueForAFeedStagedInTheSameOperationLands checks that a value is
// staged against what the operation has staged, not against the last commit:
// a feed row this operation published already carries the value it stages
// next, so the first value of a feed is not dropped.
func TestAValueForAFeedStagedInTheSameOperationLands(t *testing.T) {
	s := liveStateSession(t)
	base, _ := s.LiveStateChanged()

	var staged error
	core.LiveOperation(s, func(stage func(func(*core.LiveState)), stageValue func(string, json.RawMessage, int64, string) error) {
		stage(func(l *core.LiveState) {
			l.Feeds["greeter"] = core.LiveFeed{Name: "greeter", Kind: "state", Target: []string{"view"}, Status: "running", Attempt: 1}
		})
		staged = stageValue("greeter", json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z")
	})
	if staged != nil {
		t.Fatalf("staging a value for the row the operation staged: %v", staged)
	}
	if rev, _ := s.LiveStateChanged(); rev != base+1 {
		t.Fatalf("the operation published revision %d, want one step to %d", rev, base+1)
	}
	row := s.LiveState().Feeds["greeter"]
	if string(row.Value) != `{"n":1}` || row.ValueRev != 1 || row.ValueAt != "2026-01-01T00:00:01Z" {
		t.Fatalf("the feed carries %s at revision %d, want the value the operation staged", row.Value, row.ValueRev)
	}
}

// TestATwiceRefusedValueInOneOperationPublishesOnce checks that refusing a
// value twice for one feed in one operation is one publication. The refusal is
// staged on the operation's transaction, so the second call finds the row the
// operation already staged saying why and adds nothing: the caller learns both
// refusals, the revision steps once, and feeds_truncated counts the feed, not
// the refusals made.
func TestATwiceRefusedValueInOneOperationPublishesOnce(t *testing.T) {
	s := liveStateSession(t)
	for i := range liveValueSlots {
		id := fmt.Sprintf("feed-%02d", i)
		stageStateFeed(s, id)
		if err := core.StageLiveFeedValue(s, id, json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z"); err != nil {
			t.Fatalf("staging the value of the %dth feed: %v", i+1, err)
		}
	}
	stageStateFeed(s, "late")
	base, _ := s.LiveStateChanged()

	refusals := 0
	core.LiveOperation(s, func(stage func(func(*core.LiveState)), stageValue func(string, json.RawMessage, int64, string) error) {
		for i := range 2 {
			if err := stageValue("late", json.RawMessage(`{"n":2}`), int64(i+1), "2026-01-01T00:00:02Z"); err != nil {
				refusals++
			}
		}
	})
	if refusals != 2 {
		t.Fatalf("the operation reported %d of the two refusals, want both: a feed with no slot keeps none", refusals)
	}
	if rev, _ := s.LiveStateChanged(); rev != base+1 {
		t.Fatalf("the operation published %d revisions, want the one step to %d", rev-base, base+1)
	}
	snapshot := s.LiveState()
	if snapshot.FeedsTruncated != 1 {
		t.Fatalf("feeds_truncated is %d after two refusals for one feed, want the one refused feed", snapshot.FeedsTruncated)
	}
	if got := countValuedFeeds(snapshot); got != liveValueSlots {
		t.Fatalf("the state carries %d values, want the %d slots the session has", got, liveValueSlots)
	}
	if row := snapshot.Feeds["late"]; row.ValueRefused == "" || row.ValueRev != 0 {
		t.Fatalf("the refused feed carries %s at revision %d and says %q, want no value and the reason", row.Value, row.ValueRev, row.ValueRefused)
	}
}

// TestOneOperationCountsEveryValueSlotItTakes checks that the value slots are
// counted against what the operation has staged: two values staged in one
// operation for two empty feeds cannot both take the sixteenth slot.
func TestOneOperationCountsEveryValueSlotItTakes(t *testing.T) {
	s := liveStateSession(t)
	// Fifteen feeds hold a value, so one slot is free.
	for i := range 15 {
		id := fmt.Sprintf("feed-%02d", i)
		stageStateFeed(s, id)
		if err := core.StageLiveFeedValue(s, id, json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z"); err != nil {
			t.Fatalf("staging the value of the %dth feed: %v", i+1, err)
		}
	}
	stageStateFeed(s, "feed-15")
	stageStateFeed(s, "feed-16")

	var took, refused error
	core.LiveOperation(s, func(stage func(func(*core.LiveState)), stageValue func(string, json.RawMessage, int64, string) error) {
		took = stageValue("feed-15", json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z")
		refused = stageValue("feed-16", json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z")
	})
	if took != nil {
		t.Fatalf("the value that took the sixteenth slot was refused: %v", took)
	}
	if refused == nil {
		t.Fatalf("the value that asked for a seventeenth slot was accepted")
	}
	snapshot := s.LiveState()
	if got := countValuedFeeds(snapshot); got != 16 {
		t.Fatalf("the state carries %d values, want the 16 slots the session has", got)
	}
	if row := snapshot.Feeds["feed-16"]; row.ValueRefused == "" {
		t.Fatalf("the refused feed's row carries no reason")
	}
	if snapshot.FeedsTruncated != 1 {
		t.Fatalf("feeds_truncated is %d with one refused feed, want 1", snapshot.FeedsTruncated)
	}
}

// TestStagingAValueCopiesNoPublishedState checks what staging a state feed's
// value costs, and that the transaction still decides against what its own
// operation has staged.
//
// A value staged on a transaction that has staged nothing is decided against
// the feed's row and the count of feeds carrying a value, so the call copies
// nothing but the value: its cost is the value's own, not one copy per value
// the session already carries. An operation that has staged a change decides
// against the projection, so a row it staged already carries a value and a
// slot it took is taken.
func TestStagingAValueCopiesNoPublishedState(t *testing.T) {
	// Two sessions of the same size, so the row work a commit does is the same
	// in both: the values are the one difference. The valued one carries the
	// largest value a feed may send on every slot.
	//
	// A bus writes the coalesced observer records once a second on its own
	// goroutine, and that allocation would land in whichever measurement it
	// falls in, so the interval is put out of reach for the measurement and the
	// bound below leaves room for an unrelated goroutine's allocation anyway.
	defer core.SetObserverDropInterval(time.Hour)()
	big := json.RawMessage(`"` + strings.Repeat("v", liveValueBound-2) + `"`)
	valuedState := liveStateSession(t)
	emptyState := liveStateSession(t)
	for i := range liveValueSlots {
		id := fmt.Sprintf("feed-%02d", i)
		stageStateFeed(valuedState, id)
		stageStateFeed(emptyState, id)
		if err := core.StageLiveFeedValue(valuedState, id, big, 1, "2026-01-01T00:00:01Z"); err != nil {
			t.Fatalf("staging the value of the %dth feed: %v", i+1, err)
		}
	}

	value := json.RawMessage(`{"n":2}`)
	refused := 0
	cost := func(s *core.Session) float64 {
		return testing.AllocsPerRun(20, func() {
			if err := core.StageLiveFeedValue(s, "feed-00", value, 2, "2026-01-01T00:00:02Z"); err != nil {
				refused++
			}
		})
	}
	withValues, without := cost(valuedState), cost(emptyState)
	if refused != 0 {
		t.Fatalf("%d of the staged values were refused, want the updates of feeds that hold a slot", refused)
	}
	if withValues > without+liveStateCostSlack {
		t.Fatalf("staging a value costs %.1f allocations into a state carrying %d values of %d bytes and %.1f into the same state carrying none: the call copies the published state",
			withValues, liveValueSlots, liveValueBound, without)
	}

	// The slot count is what the operation's own rows and values make it: two
	// rows staged with their first values in one operation cannot both take the
	// sixteenth slot.
	s := liveStateSession(t)
	for i := range liveValueSlots - 1 {
		id := fmt.Sprintf("feed-%02d", i)
		stageStateFeed(s, id)
		if err := core.StageLiveFeedValue(s, id, json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z"); err != nil {
			t.Fatalf("staging the value of the %dth feed: %v", i+1, err)
		}
	}
	var took, overflow error
	core.LiveOperation(s, func(stage func(func(*core.LiveState)), stageValue func(string, json.RawMessage, int64, string) error) {
		for _, id := range []string{"late-1", "late-2"} {
			stage(func(l *core.LiveState) {
				l.Feeds[id] = core.LiveFeed{Name: id, Kind: "state", Target: []string{"view"}, Status: "running", Attempt: 1}
			})
		}
		took = stageValue("late-1", json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z")
		overflow = stageValue("late-2", json.RawMessage(`{"n":1}`), 1, "2026-01-01T00:00:01Z")
	})
	if took != nil {
		t.Fatalf("staging the value that took the last slot: %v", took)
	}
	if overflow == nil {
		t.Fatalf("the value that asked for a slot past the last one was accepted")
	}
	snapshot := s.LiveState()
	if got := countValuedFeeds(snapshot); got != liveValueSlots {
		t.Fatalf("the state carries %d values, want the %d slots the session has", got, liveValueSlots)
	}
	if row := snapshot.Feeds["late-1"]; row.ValueRev != 1 {
		t.Fatalf("the row the operation staged carries the value at revision %d, want 1", row.ValueRev)
	}
	if row := snapshot.Feeds["late-2"]; row.ValueRefused == "" {
		t.Fatalf("the refused feed's row carries no reason")
	}
	if snapshot.FeedsTruncated != 1 {
		t.Fatalf("feeds_truncated is %d with one refused feed, want 1", snapshot.FeedsTruncated)
	}
}

// TestTheBaselinePinsTheModelLimits checks the limits the baseline publishes
// for a model: the window, the largest prompt the endpoint takes and the most
// the model writes, and the limit the context is measured against.
func TestTheBaselinePinsTheModelLimits(t *testing.T) {
	s := liveStateSession(t)
	snapshot := s.LiveState()
	if got := snapshot.Model.ContextLimit; got != 8192 {
		t.Errorf("the baseline publishes the context limit %d, want the model's 8192", got)
	}
	if got := snapshot.Model.InputLimit; got != 4096 {
		t.Errorf("the baseline publishes the input limit %d, want the model's 4096", got)
	}
	if got := snapshot.Model.MaxOutput; got != 2048 {
		t.Errorf("the baseline publishes the output limit %d, want the model's 2048", got)
	}
	if got := snapshot.Context.Limit; got != 4096 {
		t.Errorf("the context is measured against %d, want the model's input limit 4096", got)
	}

	// A model whose endpoint takes a prompt as large as its window is measured
	// against the window.
	wide := liveStateSessionOn(t, core.ModelInfo{ModelID: "vendor/wide", ContextLimit: 32768})
	if got := wide.LiveState().Context.Limit; got != 32768 {
		t.Errorf("the context of a model with no input limit is measured against %d, want its window 32768", got)
	}
}

// TestTheLiveStateNamesTheModelTheWireNames checks that the baseline names the
// model the way the wire does: the name the settings use, the endpoint's
// identifier as the fallback, and the mode name a client reads to know what it
// may ask for.
func TestTheLiveStateNamesTheModelTheWireNames(t *testing.T) {
	named := liveStateSessionOn(t, core.ModelInfo{
		Name:            "friendly",
		ModelID:         "vendor/model",
		ContextLimit:    8192,
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: "reasoning_effort"},
		ReasoningLevels: []string{"off", "low"},
	})
	if got := named.LiveState().Model.Chat; got != "friendly" {
		t.Fatalf("the baseline names the chat model %q, want the name the settings use", got)
	}
	if got := named.LiveState().Model.ReasoningMode; got != "effort" {
		t.Fatalf("the baseline names the reasoning mode %q, want the effort the wire announces", got)
	}

	// A model the settings never named has no name for the wire's roles
	// either, and a model whose reasoning cannot be moved carries the zero
	// mode, which the wire names none.
	plain := liveStateSessionOn(t, core.ModelInfo{ModelID: "vendor/plain", ContextLimit: 8192})
	snapshot := plain.LiveState()
	if got := snapshot.Model.Chat; got != "" {
		t.Fatalf("the baseline names the chat model %q, want the empty name the wire's roles publish", got)
	}
	if got := snapshot.Model.ReasoningMode; got != "none" {
		t.Fatalf("the baseline names the reasoning mode of a model that controls nothing %q, want none", got)
	}
}

// TestAnEmptyLiveTransactionTakesNoRevision checks that a publication is a
// change: a transaction that stages nothing leaves the revision where it was,
// so a reader that sees a new one has something new to read.
func TestAnEmptyLiveTransactionTakesNoRevision(t *testing.T) {
	s := liveStateSession(t)
	base, changed := s.LiveStateChanged()

	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {})
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) { stage(nil) })
	select {
	case <-changed:
		t.Fatalf("an empty transaction woke the waiter of revision %d", base)
	default:
	}

	if rev, _ := s.LiveStateChanged(); rev != base {
		t.Fatalf("the empty transactions left the revision at %d, want the %d they started at", rev, base)
	}
}

// TestACutLiveStringIsMarked checks that every row string the bound cuts is
// marked as cut, so a reader tells a capped value from a whole one.
func TestACutLiveStringIsMarked(t *testing.T) {
	s := liveStateSession(t)
	long := strings.Repeat("x", 4000)
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			l.Jobs["job-1"] = core.LiveJob{Tool: long, Handle: "call-1", RunID: "run-1", Status: "running"}
			l.Feeds["greeter"] = core.LiveFeed{
				Name:      long,
				Scope:     map[string]string{"room": long},
				Kind:      "state",
				Target:    []string{"view"},
				Status:    "faulted",
				Attempt:   1,
				LastError: long,
			}
		})
	})

	snapshot := s.LiveState()
	cuts := map[string]struct {
		value string
		max   int
	}{
		"job tool":        {snapshot.Jobs["job-1"].Tool, 256},
		"feed name":       {snapshot.Feeds["greeter"].Name, 256},
		"feed last error": {snapshot.Feeds["greeter"].LastError, 1024},
		"feed scope":      {snapshot.Feeds["greeter"].Scope["room"], 1024},
	}
	for name, cut := range cuts {
		if len(cut.value) > cut.max {
			t.Errorf("the %s is %d bytes, want at most %d", name, len(cut.value), cut.max)
		}
		if !strings.HasSuffix(cut.value, "…") {
			t.Errorf("the %s was cut without the marker: %q", name, cut.value)
		}
	}
}

// TestTheFormsCarryTheRun checks what the two smaller forms hold: a client
// that could not take the whole state still reads the admission, the run and
// the revision, the summary keeps its own key set, and the minimal form
// carries nothing but the five fields it promises.
func TestTheFormsCarryTheRun(t *testing.T) {
	s := liveStateSession(t)
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			l.Admission = "busy"
			l.Run = &core.LiveRun{ID: "run-7", Phase: "settling"}
			l.Asks["ask-1"] = core.LiveAsk{Tool: "echo"}
		})
	})

	full := s.LiveState()
	fullLen := encodedLen(t, full)
	summary, ok := full.Fit(fullLen - 1)
	if !ok {
		t.Fatalf("the summary of a %d-byte state did not fit the %d-byte budget", fullLen, fullLen-1)
	}
	summaryDoc := liveFormDoc(t, summary)
	checkFormKeys(t, "the summary", summaryDoc, "session", "admission", "run", "model", "context", "rev", "counts", "truncated")
	checkFormState(t, "the summary", summaryDoc, full)

	minimal, ok := full.Fit(encodedLen(t, summary) - 1)
	if !ok {
		t.Fatalf("the minimal form did not fit below the summary")
	}
	minimalDoc := liveFormDoc(t, minimal)
	checkFormKeys(t, "the minimal form", minimalDoc, "session", "admission", "run", "rev", "truncated")
	checkFormState(t, "the minimal form", minimalDoc, full)

	// The session the minimal form carries is the id alone, so a client reads
	// the name it asked about without the rest of the identity it did not ask
	// for.
	var identity map[string]json.RawMessage
	if err := json.Unmarshal(minimalDoc["session"], &identity); err != nil {
		t.Fatalf("decoding the minimal form's session: %v", err)
	}
	checkFormKeys(t, "the minimal form's session", identity, "id")
	var id string
	if err := json.Unmarshal(identity["id"], &id); err != nil {
		t.Fatalf("decoding the minimal form's session id: %v", err)
	}
	if id != full.Session.ID {
		t.Errorf("the minimal form names the session %q, want %q", id, full.Session.ID)
	}
}

// liveFormDoc decodes one form's encoding into the keys it carries.
func liveFormDoc(t *testing.T, s core.LiveState) map[string]json.RawMessage {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(encodedLive(t, s), &doc); err != nil {
		t.Fatalf("decoding the %s form: %v", fittedForm(s), err)
	}
	return doc
}

// checkFormKeys fails unless a document carries exactly the named keys.
func checkFormKeys(t *testing.T, name string, doc map[string]json.RawMessage, want ...string) {
	t.Helper()
	for _, key := range want {
		if _, ok := doc[key]; !ok {
			t.Errorf("%s carries no %q", name, key)
		}
	}
	for key := range doc {
		if !slices.Contains(want, key) {
			t.Errorf("%s carries %q, which it does not promise", name, key)
		}
	}
}

// checkFormState fails unless a form carries the admission, the run and the
// revision of the state it was fitted from.
func checkFormState(t *testing.T, name string, doc map[string]json.RawMessage, want core.LiveState) {
	t.Helper()
	var admission string
	if err := json.Unmarshal(doc["admission"], &admission); err != nil {
		t.Fatalf("decoding %s's admission: %v", name, err)
	}
	if admission != want.Admission {
		t.Errorf("%s carries the admission %q, want %q", name, admission, want.Admission)
	}
	var run core.LiveRun
	if err := json.Unmarshal(doc["run"], &run); err != nil {
		t.Fatalf("decoding %s's run: %v", name, err)
	}
	if want.Run == nil || run.ID != want.Run.ID || run.Phase != want.Run.Phase {
		t.Errorf("%s carries the run %+v, want %+v", name, run, want.Run)
	}
	var rev int64
	if err := json.Unmarshal(doc["rev"], &rev); err != nil {
		t.Fatalf("decoding %s's revision: %v", name, err)
	}
	if rev != want.Rev {
		t.Errorf("%s carries the revision %d, want %d", name, rev, want.Rev)
	}
	var truncated bool
	if err := json.Unmarshal(doc["truncated"], &truncated); err != nil {
		t.Fatalf("decoding %s's truncated: %v", name, err)
	}
	if !truncated {
		t.Errorf("%s is not marked truncated", name)
	}
}

// TestTheBoundDoesNotChangeTheOwnerStagedScope checks that the bound caps a
// feed's scope in the state's own map: the map an owner staged is the owner's,
// and the state keeps a copy it can cut.
func TestTheBoundDoesNotChangeTheOwnerStagedScope(t *testing.T) {
	s := liveStateSession(t)
	room := strings.Repeat("r", 4000)
	scope := map[string]string{"room": room}
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			l.Feeds["greeter"] = core.LiveFeed{
				Name:    "greeter",
				Scope:   scope,
				Kind:    "state",
				Target:  []string{"view"},
				Status:  "running",
				Attempt: 1,
			}
		})
	})

	if got := scope["room"]; got != room {
		t.Fatalf("the bound cut the owner's scope map to %d bytes, want the %d it staged", len(got), len(room))
	}
	row := s.LiveState().Feeds["greeter"]
	if len(row.Scope["room"]) > 1024 || !strings.HasSuffix(row.Scope["room"], "…") {
		t.Fatalf("the state's scope value is %d bytes and marked=%v, want it cut and marked", len(row.Scope["room"]), strings.HasSuffix(row.Scope["room"], "…"))
	}
}

// TestTheSummaryCountsEveryCollection checks the summary a state too large to
// send falls back to: it names how many rows every collection held and carries
// the run, so a client that could not take the whole state still knows what
// the session is doing.
func TestTheSummaryCountsEveryCollection(t *testing.T) {
	s := liveStateSession(t)
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			l.Run = &core.LiveRun{ID: "run-1", Phase: "active"}
			l.InterruptedRuns = []string{"run-0"}
			l.Asks["ask-1"] = core.LiveAsk{Tool: "echo"}
			l.Calls["call-1"] = core.LiveCall{Tool: "echo", Eligible: true}
			l.Jobs["job-1"] = core.LiveJob{Tool: "echo", Status: "running"}
			l.Results["live-1-ji1"] = core.LiveResult{OriginKind: "job", Origin: "job-1", State: "queued"}
			l.Feeds["greeter"] = core.LiveFeed{Name: "greeter", Kind: "state", Target: []string{"view"}, Status: "running"}
			l.Asides = append(l.Asides, core.LiveAside{})
		})
	})

	snapshot := s.LiveState()
	summary, ok := snapshot.Fit(encodedLen(t, snapshot) - 1)
	if !ok {
		t.Fatalf("the summary of a state of seven collections did not fit under the state's own encoding")
	}
	want := map[string]int{
		"interrupted_runs": 1,
		"asks":             1,
		"calls":            1,
		"jobs":             1,
		"results":          1,
		"feeds":            1,
		"asides":           1,
	}
	for key, n := range want {
		if got := summary.Counts[key]; got != n {
			t.Errorf("the summary counts %d %s, want %d", got, key, n)
		}
	}
	if len(summary.Counts) != len(want) {
		t.Errorf("the summary counts %d collections, want the %d a state has: %v", len(summary.Counts), len(want), summary.Counts)
	}
	if summary.Run == nil || summary.Run.ID != "run-1" || summary.Run.Phase != "active" {
		t.Fatalf("the summary carries the run %+v, want the active run-1 the session has", summary.Run)
	}
	// The run the summary carries is the summary's own.
	summary.Run.Phase = "changed"
	if got := s.LiveState().Run.Phase; got != "active" {
		t.Fatalf("the run is %q after the summary's run was changed, want active", got)
	}
}

// countResults counts the rows in one of the given states.
func countResults(s core.LiveState, states ...string) int {
	count := 0
	for _, row := range s.Results {
		for _, state := range states {
			if row.State == state {
				count++
				break
			}
		}
	}
	return count
}

// countValuedFeeds counts the feeds that carry a value.
func countValuedFeeds(s core.LiveState) int {
	count := 0
	for _, row := range s.Feeds {
		if len(row.Value) != 0 {
			count++
		}
	}
	return count
}
