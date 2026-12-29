package cliregistry_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/provider/openai"
	"github.com/sdougbrown/poo/tool/callmcp"
	"github.com/sdougbrown/poo/tool/cliregistry"
)

// searcher is a decision model that answers by entry name.
//
// It answers every question it is asked, and it can fail on demand.
type searcher struct {
	// err is the failure the searcher returns, when it is set.
	err error
	// probability is the probability the searcher answers for a name.
	probability func(name string) float64
}

// Decide answers every question.
func (s *searcher) Decide(ctx context.Context, state any, instructions string, qs []decide.Question) ([]decide.Answer, error) {
	if s.err != nil {
		return nil, s.err
	}
	answers := make([]decide.Answer, 0, len(qs))
	for _, q := range qs {
		p := 0.5
		if s.probability != nil {
			p = s.probability(q.ID)
		}
		answers = append(answers, decide.Answer{
			ID:            q.ID,
			Probabilities: map[string]float64{"true": p, "false": 1 - p},
		})
	}
	return answers, nil
}

// systemOneServer is a decision endpoint that answers every question it
// is asked.
//
// It records how many questions each request carried, so a test can see
// how the decider split the search.
type systemOneServer struct {
	*httptest.Server
	mu sync.Mutex
	// sizes holds the number of questions of every request, in order.
	sizes []int
}

// newSystemOneServer starts the endpoint.
func newSystemOneServer(t *testing.T) *systemOneServer {
	t.Helper()
	s := &systemOneServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Questions map[string]json.RawMessage `json:"questions"`
		}
		_ = json.Unmarshal(raw, &req)
		s.mu.Lock()
		s.sizes = append(s.sizes, len(req.Questions))
		s.mu.Unlock()

		answers := map[string]any{}
		for id := range req.Questions {
			p := indexProbability(id)
			answers[id] = map[string]any{
				"probabilities": map[string]float64{"true": p, "false": 1 - p},
			}
		}
		body, _ := json.Marshal(map[string]any{
			"object":  "structured_decision",
			"id":      "decision-1",
			"created": 1730000000,
			"answers": answers,
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(s.Close)
	return s
}

// requestSizes returns the number of questions of every request.
func (s *systemOneServer) requestSizes() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.sizes...)
}

// recordingSink keeps the decision records a search wrote.
type recordingSink struct {
	mu sync.Mutex
	// recs holds the records, in the order they arrived.
	recs []decide.Decision
}

// Record keeps one record.
func (s *recordingSink) Record(ctx context.Context, rec decide.Decision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, rec)
	return nil
}

// records returns the records written.
func (s *recordingSink) records() []decide.Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]decide.Decision(nil), s.recs...)
}

// found is the search's structured result.
type found struct {
	Total   int `json:"total"`
	Results []struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Probability float64        `json:"probability"`
		Schema      map[string]any `json:"schema"`
	} `json:"results"`
}

// TestFindToolAsksFourRequests covers the split a large catalog needs:
// one question per entry, in requests of at most sixty-four, and the
// best entries first.
//
// The split belongs to the decision model, so the test asks a real
// systemone decider and counts the requests its endpoint receives.
func TestFindToolAsksFourRequests(t *testing.T) {
	catalog := wideCatalog(t)
	server := newSystemOneServer(t)
	model := openai.NewSystemOneDecider(openai.SystemOneConfig{
		Endpoint: server.URL,
		Model:    "test-model",
	})

	res, err := preparedCall(t, cliregistry.NewFind(cli.FixedOfferings(catalog.Offered())), `{"intent":"print the words I give it"}`, core.ToolEnv{Decider: model})
	if err != nil {
		t.Fatalf("searching: %v", err)
	}

	// Two hundred entries in requests of sixty-four: four requests.
	sizes := server.requestSizes()
	if len(sizes) != 4 {
		t.Fatalf("the search made %d requests, want 4", len(sizes))
	}
	total := 0
	for i, size := range sizes {
		if size > decide.MaxQuestionsPerRequest {
			t.Errorf("the request %d holds %d questions, the most is %d", i, size, decide.MaxQuestionsPerRequest)
		}
		total += size
	}
	if total != catalog.Len() {
		t.Errorf("the search asked %d questions for %d entries", total, catalog.Len())
	}
	// The decider's own count agrees: one call, four requests.
	if got := model.Requests(); got != len(sizes) {
		t.Errorf("the decider reports %d requests, and the endpoint saw %d", got, len(sizes))
	}

	// The best eight, best first.
	var body found
	if err := json.Unmarshal(res.Structured, &body); err != nil {
		t.Fatalf("decoding the result %q: %v", res.Structured, err)
	}
	if body.Total != catalog.Len() {
		t.Errorf("the result says %d entries, want %d", body.Total, catalog.Len())
	}
	if len(body.Results) != cliregistry.DefaultTopK {
		t.Fatalf("the search returned %d entries, want %d", len(body.Results), cliregistry.DefaultTopK)
	}
	for i := 1; i < len(body.Results); i++ {
		if body.Results[i-1].Probability < body.Results[i].Probability {
			t.Fatalf("the entries are not ordered by p(yes): %v", body.Results)
		}
	}
	// tool-199 has the highest probability, so it leads the list, and
	// its schema comes with it.
	if got := body.Results[0].Name; got != wideName(199) {
		t.Errorf("the first entry is %q, want %q", got, wideName(199))
	}
	if body.Results[0].Schema == nil {
		t.Error("the first entry carries no argument schema")
	}
	// The text the model reads lists the entries in the same order.
	first := strings.Index(res.Text, wideName(199))
	second := strings.Index(res.Text, wideName(198))
	if first < 0 || second < 0 || first > second {
		t.Errorf("the text %q does not list the best entries first", res.Text)
	}
	if !strings.Contains(res.Text, "args: ") {
		t.Errorf("the text %q does not carry the argument schemas", res.Text)
	}
}

// TestOneSearchWritesOneDecisionRecord covers the record: a search is one
// logical decision, so it leaves one record behind, and the record names
// every question the search asked.
func TestOneSearchWritesOneDecisionRecord(t *testing.T) {
	sink := &recordingSink{}
	model := decide.Recorded(&searcher{probability: indexProbability}, sink, "session")

	if _, err := preparedCall(t, cliregistry.NewFind(cli.FixedOfferings(wideCatalog(t).Offered())), `{"intent":"print the words"}`, core.ToolEnv{Decider: model}); err != nil {
		t.Fatalf("searching: %v", err)
	}

	records := sink.records()
	if len(records) != 1 {
		t.Fatalf("one search wrote %d decision records, want 1", len(records))
	}
	if got := len(records[0].Questions); got != 200 {
		t.Errorf("the record holds %d questions, want the catalog's 200", got)
	}
}

// malformedDecider answers every question, then breaks the answer set
// the way the kind names.
func malformedDecider(kind string) decide.Decider {
	return decide.DeciderFunc(func(ctx context.Context, state any, instructions string, qs []decide.Question) ([]decide.Answer, error) {
		answers := make([]decide.Answer, 0, len(qs))
		for _, q := range qs {
			answers = append(answers, decide.Answer{ID: q.ID, Probabilities: map[string]float64{"true": 0.5, "false": 0.5}})
		}
		if len(answers) == 0 {
			return answers, nil
		}
		switch kind {
		case "missing":
			return answers[:len(answers)-1], nil
		case "duplicate":
			answers[len(answers)-1] = answers[0]
		case "bad-distribution":
			answers[0].Probabilities = map[string]float64{"true": 0.9, "false": 0.9}
		}
		return answers, nil
	})
}

// TestMalformedAnswersFallBackToLexical covers the search's own answer check:
// answers that do not match the questions fall back to deterministic lexical
// matching instead of returning a ranking built from broken probabilities.
func TestMalformedAnswersFallBackToLexical(t *testing.T) {
	for _, kind := range []string{"missing", "duplicate", "bad-distribution"} {
		t.Run(kind, func(t *testing.T) {
			res, err := preparedCall(t, cliregistry.NewFind(cli.FixedOfferings(fixtureCatalog(t).Offered())), `{"intent":"say hello"}`, core.ToolEnv{Decider: malformedDecider(kind)})
			if err != nil || res.IsError {
				t.Fatalf("bad answers produced result=%+v err=%v", res, err)
			}
			if !strings.Contains(res.Text, "say: Say hello") {
				t.Fatalf("lexical fallback missed matching entry: %q", res.Text)
			}
		})
	}
}

// TestMalformedAnswersKeepDiagnostic covers the record: the session's
// recording wrapper writes the reason the answers did not add up even though
// find_tool falls back cleanly to lexical search for the model.
func TestMalformedAnswersKeepDiagnostic(t *testing.T) {
	sink := pootest.NewSink()
	transport := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{Name: cliregistry.FindToolName, Arguments: json.RawMessage(`{"intent":"say hello"}`)}}},
		pootest.Turn{Text: "recovered"},
	)
	session, err := core.New(core.Options{
		Transport: transport, Sink: sink, SessionID: "s1",
		Model:     core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		Tools:     map[string]core.Tool{cliregistry.FindToolName: cliregistry.NewFind(cli.FixedOfferings(fixtureCatalog(t).Offered()))},
		ToolOrder: []string{cliregistry.FindToolName},
		Decider:   malformedDecider("bad-distribution"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if _, err := session.Prompt(context.Background(), "find a tool"); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := lastToolResult(t, transport); !strings.Contains(got, "say: Say hello") {
		t.Fatalf("model did not receive lexical fallback result: %q", got)
	}
	var records []*core.DecisionRecord
	for _, record := range sink.Records() {
		if decision, ok := record.(*core.DecisionRecord); ok {
			records = append(records, decision)
		}
	}
	if len(records) != 1 {
		t.Fatalf("got %d decision records, want 1", len(records))
	}
	if records[0].Error == "" || records[0].Outcome == decide.ResultOK {
		t.Fatalf("search failed but decision record says outcome=%q error=%q", records[0].Outcome, records[0].Error)
	}
}

// TestTheSearchRanksByProbability covers the ranking: the entries come
// back by the probability the model gave them, not by their names.
func TestTheSearchRanksByProbability(t *testing.T) {
	catalog := wideCatalog(t)
	scores := map[string]float64{wideName(3): 0.95, wideName(117): 0.85, wideName(42): 0.75}
	model := &searcher{probability: func(name string) float64 {
		if p, ok := scores[name]; ok {
			return p
		}
		return 0.1
	}}

	res, err := preparedCall(t, cliregistry.NewFind(cli.FixedOfferings(catalog.Offered())).WithTopK(3), `{"intent":"print the words"}`, core.ToolEnv{Decider: model})
	if err != nil {
		t.Fatalf("searching: %v", err)
	}
	var body found
	if err := json.Unmarshal(res.Structured, &body); err != nil {
		t.Fatalf("decoding the result %q: %v", res.Structured, err)
	}
	want := []string{wideName(3), wideName(117), wideName(42)}
	if len(body.Results) != len(want) {
		t.Fatalf("the search returned %d entries, want %d", len(body.Results), len(want))
	}
	for i, name := range want {
		if body.Results[i].Name != name || body.Results[i].Probability != scores[name] {
			t.Errorf("the entry %d is %q at %v, want %q at %v",
				i, body.Results[i].Name, body.Results[i].Probability, name, scores[name])
		}
		entry, ok := catalog.Lookup(name)
		if !ok {
			t.Fatalf("the catalog has no entry named %q", name)
		}
		if body.Results[i].Description != entry.Description {
			t.Errorf("the entry %q carries the description %q, want %q",
				name, body.Results[i].Description, entry.Description)
		}
		if !reflect.DeepEqual(body.Results[i].Schema, entry.Schema) {
			t.Errorf("the entry %q carries the schema %v, want %v",
				name, body.Results[i].Schema, entry.Schema)
		}
	}
}

// TestFindToolLexicalSearchWithoutDecider covers deterministic lexical and
// regex ranking when no decision model is configured.
func TestFindToolLexicalSearchWithoutDecider(t *testing.T) {
	offered := append(fixtureCatalog(t).Offered(),
		cli.Offered{
			Name:        "fixture/echo",
			Description: "Answers with the text it is given",
			Schema:      map[string]any{"type": "object", "properties": map[string]any{"message": map[string]any{"type": "string"}}},
			Dispatcher:  callmcpName,
			Argument:    "name",
			ReadOnly:    true,
		},
		cli.Offered{
			Name:        "git_status",
			Description: "Inspect working tree changes",
			Schema:      map[string]any{"type": "object", "properties": map[string]any{"short": map[string]any{"type": "boolean"}}},
			Dispatcher:  cliregistry.CallToolName,
			Argument:    cli.CommandArgument,
		},
	)
	tool := cliregistry.NewFind(cli.FixedOfferings(offered))

	t.Run("exact name match ranks first", func(t *testing.T) {
		res, err := preparedCall(t, tool, `{"intent":"git_status"}`, core.ToolEnv{})
		if err != nil || res.IsError {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		var body found
		if err := json.Unmarshal(res.Structured, &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Results) == 0 || body.Results[0].Name != "git_status" || body.Results[0].Probability != 1.0 {
			t.Fatalf("results = %+v, want git_status at 1.0", body.Results)
		}
	})

	t.Run("multi-name batch query matches only the named tools", func(t *testing.T) {
		res, err := preparedCall(t, tool, `{"intent":"say, git_status"}`, core.ToolEnv{})
		if err != nil || res.IsError {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		var body found
		if err := json.Unmarshal(res.Structured, &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Results) != 2 || body.Results[0].Probability != 0.95 || body.Results[1].Probability != 0.95 {
			t.Fatalf("expected exactly 2 exact-batch hits, got %+v", body.Results)
		}
		if !strings.Contains(res.Text, "say:") || !strings.Contains(res.Text, "git_status:") {
			t.Fatalf("expected both say and git_status in %q", res.Text)
		}
	})

	t.Run("regex pattern matches names", func(t *testing.T) {
		res, err := preparedCall(t, tool, `{"intent":"echo|status"}`, core.ToolEnv{})
		if err != nil || res.IsError {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		if !strings.Contains(res.Text, "fixture/echo") || !strings.Contains(res.Text, "git_status") {
			t.Fatalf("regex missed expected hits: %q", res.Text)
		}
	})

	t.Run("description and argument token matching", func(t *testing.T) {
		res, err := preparedCall(t, tool, `{"intent":"working tree changes"}`, core.ToolEnv{})
		if err != nil || res.IsError {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		if !strings.Contains(res.Text, "git_status") {
			t.Fatalf("description match missed git_status: %q", res.Text)
		}

		// "message" appears only in fixture/echo's schema properties, not in
		// any tool name or description.
		argRes, err := preparedCall(t, tool, `{"intent":"message"}`, core.ToolEnv{})
		if err != nil || argRes.IsError {
			t.Fatalf("arg result=%+v err=%v", argRes, err)
		}
		var argBody found
		if err := json.Unmarshal(argRes.Structured, &argBody); err != nil {
			t.Fatal(err)
		}
		if len(argBody.Results) != 1 || argBody.Results[0].Name != "fixture/echo" {
			t.Fatalf("argument-token match results = %+v, want only fixture/echo", argBody.Results)
		}
	})

	t.Run("wildcard lists available tools up to topK", func(t *testing.T) {
		res, err := preparedCall(t, tool, `{"intent":"*"}`, core.ToolEnv{})
		if err != nil || res.IsError {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		var body found
		if err := json.Unmarshal(res.Structured, &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Results) != len(offered) {
			t.Fatalf("got %d results, want %d", len(body.Results), len(offered))
		}
	})

	t.Run("zero matches on small offering lists available names without error", func(t *testing.T) {
		res, err := preparedCall(t, tool, `{"intent":"zzzz_nonexistent"}`, core.ToolEnv{})
		if err != nil || res.IsError {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		if !strings.Contains(res.Text, "0 of ") || !strings.Contains(res.Text, "Available tools:") || !strings.Contains(res.Text, "git_status") {
			t.Fatalf("unexpected zero-match output: %q", res.Text)
		}
	})

	t.Run("acronym boundaries split for lexical matching", func(t *testing.T) {
		acronymTool := cliregistry.NewFind(cli.FixedOfferings([]cli.Offered{{
			Name:        "HTTPServer",
			Description: "Listens for connections",
			Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
			Dispatcher:  cliregistry.CallToolName,
			Argument:    cli.CommandArgument,
		}}))
		res, err := preparedCall(t, acronymTool, `{"intent":"tcp server"}`, core.ToolEnv{})
		if err != nil || res.IsError {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		if !strings.Contains(res.Text, "HTTPServer:") {
			t.Fatalf("acronym split missed HTTPServer for query %q: %q", "tcp server", res.Text)
		}
	})

	t.Run("exact tool name beats wildcard keyword", func(t *testing.T) {
		large := make([]cli.Offered, 0, 21)
		for i := 0; i < 20; i++ {
			large = append(large, cli.Offered{
				Name:        fmt.Sprintf("entry-%03d", i),
				Description: "Unrelated entry",
				Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
				Dispatcher:  cliregistry.CallToolName,
				Argument:    cli.CommandArgument,
			})
		}
		large = append(large, cli.Offered{
			Name:        "list",
			Description: "List items",
			Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
			Dispatcher:  cliregistry.CallToolName,
			Argument:    cli.CommandArgument,
		})
		res, err := preparedCall(t, cliregistry.NewFind(cli.FixedOfferings(large)), `{"intent":"list"}`, core.ToolEnv{})
		if err != nil || res.IsError {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		var body found
		if err := json.Unmarshal(res.Structured, &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Results) != 1 || body.Results[0].Name != "list" || body.Results[0].Probability != 1.0 {
			t.Fatalf("results = %+v, want only exact match list at 1.0", body.Results)
		}
	})

	t.Run("space-separated phrase does not drop compound tool match", func(t *testing.T) {
		phraseTool := cliregistry.NewFind(cli.FixedOfferings([]cli.Offered{
			{
				Name:        "git",
				Description: "Run git",
				Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
				Dispatcher:  cliregistry.CallToolName,
				Argument:    cli.CommandArgument,
			},
			{
				Name:        "status",
				Description: "Show service status",
				Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
				Dispatcher:  cliregistry.CallToolName,
				Argument:    cli.CommandArgument,
			},
			{
				Name:        "git_status",
				Description: "Inspect working tree changes",
				Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
				Dispatcher:  cliregistry.CallToolName,
				Argument:    cli.CommandArgument,
			},
		}))
		res, err := preparedCall(t, phraseTool, `{"intent":"git status"}`, core.ToolEnv{})
		if err != nil || res.IsError {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		var body found
		if err := json.Unmarshal(res.Structured, &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Results) == 0 || body.Results[0].Name != "git_status" {
			t.Fatalf("results = %+v, want git_status ranked first", body.Results)
		}
	})

	t.Run("nil offering returns zero hits cleanly", func(t *testing.T) {
		res, err := preparedCall(t, cliregistry.NewFind(nil), `{"intent":"anything"}`, core.ToolEnv{})
		if err != nil || res.IsError || !strings.Contains(res.Text, "0 of 0") {
			t.Fatalf("nil offering result=%+v err=%v", res, err)
		}
	})
}

// TestFindToolFallsBackToLexicalOnDeciderError covers decider failures: the
// tool falls back to lexical matching instead of stranding the session or
// returning a fatal error.
func TestFindToolFallsBackToLexicalOnDeciderError(t *testing.T) {
	tool := cliregistry.NewFind(cli.FixedOfferings(wideCatalog(t).Offered()))
	model := &searcher{err: errors.New("the decision model is down")}

	res, err := preparedCall(t, tool, `{"intent":"tool-042"}`, core.ToolEnv{Decider: model})
	if err != nil || res.IsError {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Text, wideName(42)) {
		t.Fatalf("fallback missed %q: %q", wideName(42), res.Text)
	}

	// Unmatched query over a large catalog stays concise and never dumps all 200 names.
	none, err := preparedCall(t, tool, `{"intent":"zzzz_nonexistent"}`, core.ToolEnv{Decider: model})
	if err != nil || none.IsError {
		t.Fatalf("none result=%+v err=%v", none, err)
	}
	if strings.Contains(none.Text, wideName(0)) || !strings.Contains(none.Text, "0 of 200") {
		t.Fatalf("large-catalog zero-match output unexpected: %q", none.Text)
	}
}

// TestAFailedSearchIsNotFatal covers the session: a decider error — even one
// wrapping core.ErrFatal — falls back to lexical search and never settles the
// run as tool_fatal.
func TestAFailedSearchIsNotFatal(t *testing.T) {
	model := &searcher{err: fmt.Errorf("%w: %w", decide.ErrDeferred, core.ErrFatal)}
	transport := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{
			Name:      cliregistry.FindToolName,
			Arguments: json.RawMessage(`{"intent":"tool-007"}`),
		}}},
		pootest.Turn{Text: "recovered"},
	)
	session, err := core.New(core.Options{
		Transport: transport,
		Tools:     map[string]core.Tool{cliregistry.FindToolName: cliregistry.NewFind(cli.FixedOfferings(wideCatalog(t).Offered()))},
		ToolOrder: []string{cliregistry.FindToolName},
		Sink:      pootest.NewSink(),
		SessionID: "s1",
		Model:     core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		Decider:   model,
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	defer session.Close()

	if _, err := session.Prompt(context.Background(), "find a tool"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	result, err := session.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if result.Reason == core.ReasonToolFatal {
		t.Errorf("a failed search settled %q", result.Reason)
	}
	if got := lastToolResult(t, transport); !strings.Contains(got, wideName(7)) {
		t.Errorf("the model reads %q, want lexical fallback hit %q", got, wideName(7))
	}
}

// TestFindToolRefusesAnEmptyIntent covers the arguments.
func TestFindToolRefusesAnEmptyIntent(t *testing.T) {
	tool := cliregistry.NewFind(cli.FixedOfferings(fixtureCatalog(t).Offered()))
	for _, args := range []string{`{"intent":""}`, `{"intent":"  "}`, `{}`, `{"intent":5}`, `{"nope":"x"}`} {
		if _, err := tool.Prepare(json.RawMessage(args), core.PrepareEnv{}); err == nil {
			t.Errorf("%s prepared a search", args)
		}
	}
}

// TestCallStillWorksForANameTheSearchMissed covers the pair: a search
// narrows the catalog, and it does not gate the call. An entry the search
// did not return is still callable.
func TestCallStillWorksForANameTheSearchMissed(t *testing.T) {
	catalog := wideCatalog(t)
	find := cliregistry.NewFind(cli.FixedOfferings(catalog.Offered()))
	model := &searcher{probability: indexProbability}
	res, err := preparedCall(t, find, `{"intent":"print the words"}`, core.ToolEnv{Decider: model})
	if err != nil {
		t.Fatalf("searching: %v", err)
	}
	if strings.Contains(res.Text, wideName(0)+":") {
		t.Fatalf("the search returned %q, so the test proves nothing", wideName(0))
	}

	callTool := cliregistry.NewCall(catalog)
	prepared, err := callTool.Prepare(json.RawMessage(fmt.Sprintf(`{"command":%q,"args":{}}`, wideName(0))), core.PrepareEnv{})
	if err != nil {
		t.Fatalf("preparing an entry the search did not return: %v", err)
	}
	called, err := callTool.Call(context.Background(), prepared, core.ToolEnv{})
	if err != nil {
		t.Fatalf("calling an entry the search did not return: %v", err)
	}
	if called.IsError {
		t.Errorf("the call failed: %q", called.Text)
	}
}

// preparedCall validates a find_tool call and runs it.
func preparedCall(t *testing.T, tool *cliregistry.FindTool, args string, env core.ToolEnv) (core.ToolResult, error) {
	t.Helper()
	prepared, err := tool.Prepare(json.RawMessage(args), core.PrepareEnv{})
	if err != nil {
		t.Fatalf("preparing %s: %v", args, err)
	}
	return tool.Call(context.Background(), prepared, env)
}

// indexProbability makes the later entries fit better, so the ranking is
// predictable from the name.
func indexProbability(name string) float64 {
	index, err := strconv.Atoi(strings.TrimPrefix(name, "tool-"))
	if err != nil {
		return 0.5
	}
	return float64(index) / 199
}

// TestAHitNamesTheToolThatCallsIt covers the routing: the search returns the
// catalog's entries and the MCP tools a session's servers listed together, and
// each hit names the tool that runs it and the argument that names it, because a
// name alone does not say whether call_cli or call_mcp reaches it.
func TestAHitNamesTheToolThatCallsIt(t *testing.T) {
	find := cliregistry.NewFind(cli.FixedOfferings(append(fixtureCatalog(t).Offered(), cli.Offered{
		Name:        "fixture/echo",
		Description: "answers with what it is given",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
		Dispatcher:  callmcpName,
		Argument:    "name",
		ReadOnly:    true,
	})))
	res, err := preparedCall(t, find, `{"intent":"say something"}`, core.ToolEnv{Decider: &searcher{probability: indexProbability}})
	if err != nil {
		t.Fatalf("searching: %v", err)
	}

	// The catalog's entries are called through call_cli, the MCP tool through
	// the call the entry names.
	for _, want := range []string{
		"call it with " + cliregistry.CallToolName + `, passing "say" as "command".`,
		"call it with " + callmcpName + `, passing "fixture/echo" as "name".`,
		"fixture/echo (read-only): answers with what it is given",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("the text %q does not carry %q", res.Text, want)
		}
	}
	// The structured result carries the same routing, so a consumer reads what
	// the model reads.
	var body struct {
		Results []struct {
			Name        string `json:"name"`
			Dispatcher  string `json:"dispatcher"`
			Argument    string `json:"argument"`
			ReadOnly    bool   `json:"read_only"`
			Destructive bool   `json:"destructive"`
		} `json:"results"`
	}
	if err := json.Unmarshal(res.Structured, &body); err != nil {
		t.Fatalf("decoding the result %q: %v", res.Structured, err)
	}
	found := map[string]struct{ dispatcher, argument string }{}
	for _, hit := range body.Results {
		found[hit.Name] = struct{ dispatcher, argument string }{hit.Dispatcher, hit.Argument}
	}
	if got := found["say"]; got.dispatcher != cliregistry.CallToolName || got.argument != cli.CommandArgument {
		t.Errorf("the catalog's hit routes through %+v, want the call and its command", got)
	}
	if got := found["fixture/echo"]; got.dispatcher != callmcpName || got.argument != "name" {
		t.Errorf("the MCP hit routes through %+v, want the call and its name", got)
	}
}

// TestTwoEntriesOfOneNameAreBothReachable covers the collision: a server may
// list a tool whose name a registered command already holds, and the search
// returns both, each with the call that runs it.
func TestTwoEntriesOfOneNameAreBothReachable(t *testing.T) {
	// The intent fits both, so the ranking cannot hide one of them.
	find := cliregistry.NewFind(cli.FixedOfferings(append(fixtureCatalog(t).Offered(), cli.Offered{
		Name:        "say",
		Description: "an MCP tool that answers too",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
		Dispatcher:  callmcpName,
		Argument:    "name",
	})))
	res, err := preparedCall(t, find, `{"intent":"say something"}`, core.ToolEnv{Decider: &searcher{probability: func(string) float64 { return 0.9 }}})
	if err != nil {
		t.Fatalf("searching: %v", err)
	}
	if !strings.Contains(res.Text, "call it with "+cliregistry.CallToolName+`, passing "say" as "command".`) {
		t.Errorf("the catalog's entry of the name is missing: %q", res.Text)
	}
	if !strings.Contains(res.Text, "call it with "+callmcpName+`, passing "say" as "name".`) {
		t.Errorf("the MCP tool of the name is missing: %q", res.Text)
	}
	if got := strings.Count(res.Text, "\nsay"); got < 2 {
		t.Errorf("the text carries the name %d times, want both entries: %q", got, res.Text)
	}
}

// TestOneSearchAsksOneQuestionPerEntry covers the questions: each entry is one
// question, and two entries of one name are asked apart, so a decider's answers
// name every entry the search returns.
func TestOneSearchAsksOneQuestionPerEntry(t *testing.T) {
	counting := &countingDecider{}
	find := cliregistry.NewFind(cli.FixedOfferings(append(fixtureCatalog(t).Offered(), cli.Offered{
		Name:       "say",
		Dispatcher: callmcpName,
		Argument:   "name",
	})))
	if _, err := preparedCall(t, find, `{"intent":"say something"}`, core.ToolEnv{Decider: counting}); err != nil {
		t.Fatalf("searching: %v", err)
	}
	if len(counting.questions) != 3 {
		t.Fatalf("the search asked %d questions, want one per entry and per offering", len(counting.questions))
	}
	seen := map[string]bool{}
	for _, question := range counting.questions {
		if seen[question.ID] {
			t.Errorf("two questions share the identifier %q", question.ID)
		}
		seen[question.ID] = true
	}
}

// countingDecider answers every question and keeps them.
type countingDecider struct {
	// questions are the questions it was asked, in order.
	questions []decide.Question
}

// Decide answers yes to every question.
func (d *countingDecider) Decide(_ context.Context, _ any, _ string, questions []decide.Question) ([]decide.Answer, error) {
	d.questions = append(d.questions, questions...)
	answers := make([]decide.Answer, 0, len(questions))
	for _, question := range questions {
		answers = append(answers, decide.Answer{ID: question.ID, Probabilities: map[string]float64{"true": 0.5, "false": 0.5}})
	}
	return answers, nil
}

// callmcpName is the name of the tool that calls an MCP tool. The search does
// not link the package the tool lives in, so the name a session offers is the
// caller's to pass.
const callmcpName = "call_mcp"

// TestARepeatedToolNameKeepsItsOwnQuestion covers the identity of a question:
// a server may list the same tool name more than once — the list is the
// server's own, and nothing dedups it — so beyond the name and the
// dispatcher's own form, a further copy is asked under the first numbered
// identifier that is free. The question set stays one a decider accepts, and
// every duplicate keeps its own hit.
func TestARepeatedToolNameKeepsItsOwnQuestion(t *testing.T) {
	mcpEntry := cli.Offered{
		Name:        "fixture/echo",
		Dispatcher:  callmcp.CallToolName,
		Argument:    callmcp.NameArgument,
		Description: "answers with what it is given",
	}
	offered := []cli.Offered{mcpEntry, mcpEntry, mcpEntry}
	var qs []decide.Question
	decider := decide.DeciderFunc(func(ctx context.Context, state any, instructions string, questions []decide.Question) ([]decide.Answer, error) {
		qs = questions
		answers := make([]decide.Answer, 0, len(questions))
		for _, q := range questions {
			answers = append(answers, decide.Answer{ID: q.ID, Probabilities: map[string]float64{"true": 0.9, "false": 0.1}})
		}
		return answers, nil
	})
	res, err := preparedCall(t, cliregistry.NewFind(cli.FixedOfferings(offered)), `{"intent":"echo the words"}`, core.ToolEnv{Decider: decider})
	if err != nil {
		t.Fatalf("searching: %v", err)
	}
	// The question set is one a decider accepts: every identifier is its
	// own, whatever the server's list held.
	if err := decide.ValidateQuestions(qs); err != nil {
		t.Errorf("the question set is not a valid one: %v", err)
	}
	var body found
	if err := json.Unmarshal(res.Structured, &body); err != nil {
		t.Fatalf("decoding the result %q: %v", res.Structured, err)
	}
	if body.Total != 3 || len(body.Results) != 3 {
		t.Errorf("the search returned %d of %d hits, want every repeated entry kept: %+v", len(body.Results), body.Total, body.Results)
	}
}

// TestASearchReadsTheOfferingAsItIsNow covers the offering's liveness: the
// search reads the offering at the moment it runs, so an offering that
// changed under the session — a server that relaunched and listed its tools
// again — is searched as it is, and the entries a search already returned
// stay what they were.
func TestASearchReadsTheOfferingAsItIsNow(t *testing.T) {
	// The offering is a generation swap in miniature: the first read
	// lists one tool, and every read after the swap lists the other.
	mu := sync.Mutex{}
	relaunched := false
	offering := cli.Offerings(func() []cli.Offered {
		mu.Lock()
		defer mu.Unlock()
		if relaunched {
			return []cli.Offered{{
				Name:        "fixture/relaunched",
				Description: "the tool of the server that came back",
				Dispatcher:  callmcpName,
				Argument:    "name",
			}}
		}
		return []cli.Offered{{
			Name:        "fixture/echo",
			Description: "the tool of the server that started",
			Dispatcher:  callmcpName,
			Argument:    "name",
		}}
	})
	find := cliregistry.NewFind(offering)
	model := &searcher{probability: func(string) float64 { return 0.9 }}

	first, err := preparedCall(t, find, `{"intent":"run the tool"}`, core.ToolEnv{Decider: model})
	if err != nil {
		t.Fatalf("searching the offering: %v", err)
	}
	if !strings.Contains(first.Text, "fixture/echo") || strings.Contains(first.Text, "fixture/relaunched") {
		t.Errorf("the first search read %q, want the tool of the server that started", first.Text)
	}

	mu.Lock()
	relaunched = true
	mu.Unlock()
	second, err := preparedCall(t, find, `{"intent":"run the tool"}`, core.ToolEnv{Decider: model})
	if err != nil {
		t.Fatalf("searching the relaunched offering: %v", err)
	}
	if !strings.Contains(second.Text, "fixture/relaunched") || strings.Contains(second.Text, "fixture/echo") {
		t.Errorf("the second search read %q, want the tool of the server that came back", second.Text)
	}
	// The first answer stands as it was read: a search's result is a
	// snapshot's own, not a window onto whatever the offering holds now.
	if !strings.Contains(first.Text, "fixture/echo") {
		t.Errorf("the first search's answer changed under the session: %q", first.Text)
	}
}

func TestFindToolSearchesDeferredNativeTools(t *testing.T) {
	find := cliregistry.NewFind(nil)
	env := core.ToolEnv{
		DeferredTools: []core.DeferredTool{
			{
				Name:        "bash",
				Description: "Run a shell command",
				Schema:      json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`),
				Guidance:    "Run commands inside the working directory.",
			},
			{
				Name:        "edit",
				Description: "Replace text in a file",
				Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"}},"required":["path","old_string","new_string"]}`),
				Guidance:    "Read the file before editing.",
			},
			{
				Name:        "scripts",
				Description: "Save reusable bash scripts",
				Schema:      json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}}}`),
				Guidance:    "Save scripts here.",
			},
		},
	}

	res, err := preparedCall(t, find, `{"intent":"bash, edit"}`, env)
	if err != nil || res.IsError {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Text, `call it directly as tool "bash".`) {
		t.Errorf("missing direct call hint for bash: %q", res.Text)
	}
	if !strings.Contains(res.Text, `call it directly as tool "edit".`) {
		t.Errorf("missing direct call hint for edit: %q", res.Text)
	}
	if strings.Contains(res.Text, "scripts:") {
		t.Errorf("exact-name batch query should not return unrelated description-overlap hits: %q", res.Text)
	}
	if !strings.Contains(res.Text, "guidance:\nRun commands inside the working directory.") {
		t.Errorf("missing guidance for bash: %q", res.Text)
	}
	if !strings.Contains(res.Text, `"old_string"`) {
		t.Errorf("missing full schema for edit: %q", res.Text)
	}
}
