package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
)

type guidedTool struct {
	name    string
	section string
}

func (g guidedTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        g.name,
		Description: "Run " + g.name + " action",
		Class:       core.ClassReadOnly,
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"target": {"type": "string", "description": "Target name"}
			},
			"required": ["target"],
			"additionalProperties": false
		}`),
	}
}

func (g guidedTool) PromptSection(prompt.Env) string { return g.section }

func (g guidedTool) Prepare(args json.RawMessage, _ core.PrepareEnv) (core.Prepared, error) {
	var in struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, core.InvalidArgsf("bad json: %v", err)
	}
	if strings.TrimSpace(in.Target) == "" {
		return nil, core.InvalidArgsf("target must not be empty")
	}
	return guidedPrepared{target: in.Target}, nil
}

type guidedPrepared struct{ target string }

func (p guidedPrepared) Target() string  { return p.target }
func (p guidedPrepared) Summary() string { return "target=" + p.target }

func (g guidedTool) Call(_ context.Context, prepared core.Prepared, _ core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{Text: "ok:" + prepared.(guidedPrepared).target}, nil
}

type probeFindTool struct {
	sawEnv  prompt.Env
	sawDefs []core.DeferredTool
}

func (p *probeFindTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "find_tool",
		Description: "Load deferred tool schemas",
		Class:       core.ClassReadOnly,
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {"intent": {"type": "string"}},
			"required": ["intent"],
			"additionalProperties": false
		}`),
	}
}

func (p *probeFindTool) PromptSection(env prompt.Env) string {
	p.sawEnv = env
	return "FIND_TOOL_SECTION deferred=" + strings.Join(env.DeferredTools, ",")
}

func (p *probeFindTool) Prepare(args json.RawMessage, _ core.PrepareEnv) (core.Prepared, error) {
	return probeFindPrepared{}, nil
}

type probeFindPrepared struct{}

func (p probeFindPrepared) Target() string  { return "find_tool" }
func (p probeFindPrepared) Summary() string { return "find_tool" }

func (p *probeFindTool) Call(_ context.Context, _ core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	p.sawDefs = append([]core.DeferredTool(nil), env.DeferredTools...)
	return core.ToolResult{Text: "loaded"}, nil
}

func TestDeferredToolsSendStubSchemasAndKeepValidation(t *testing.T) {
	find := &probeFindTool{}
	tr := scripted([]fakeResponse{
		// 1. Call deferred tool with missing required field (schema validation failure).
		{calls: []core.ToolCall{{CallID: "c1", Name: "alpha", Arguments: json.RawMessage(`{}`)}}},
		// 2. Call deferred tool with blank string (Prepare ErrInvalidArgs failure).
		{calls: []core.ToolCall{{CallID: "c2", Name: "alpha", Arguments: json.RawMessage(`{"target":"   "}`)}}},
		// 3. Call find_tool to inspect env.DeferredTools.
		{calls: []core.ToolCall{{CallID: "c3", Name: "find_tool", Arguments: json.RawMessage(`{"intent":"alpha"}`)}}},
		// 4. Call deferred tool directly with valid arguments.
		{calls: []core.ToolCall{{CallID: "c4", Name: "alpha", Arguments: json.RawMessage(`{"target":"hello"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.SystemPrompt = ""
	opts.Tools = map[string]core.Tool{
		"alpha":     guidedTool{name: "alpha", section: "ALPHA_GUIDANCE_SECRET"},
		"beta":      guidedTool{name: "beta", section: "BETA_GUIDANCE_VISIBLE"},
		"find_tool": find,
	}
	opts.ToolOrder = []string{"alpha", "beta", "find_tool"}
	opts.DeferredTools = []string{"alpha"}

	s := newTestSession(t, opts)
	runSession(t, s, "test deferred tools")

	reqs := tr.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least one transport request")
	}
	req := reqs[0]

	// Prompt omits deferred tool guidance but keeps non-deferred and find_tool guidance.
	systemPrompt := ""
	for _, msg := range req.Messages {
		if msg.Role == core.RoleSystem {
			systemPrompt += msg.Text()
		}
	}
	if strings.Contains(systemPrompt, "ALPHA_GUIDANCE_SECRET") {
		t.Errorf("system prompt leaked deferred tool guidance: %s", systemPrompt)
	}
	if !strings.Contains(systemPrompt, "BETA_GUIDANCE_VISIBLE") {
		t.Errorf("system prompt missing non-deferred tool guidance")
	}
	if !strings.Contains(systemPrompt, "FIND_TOOL_SECTION deferred=alpha") {
		t.Errorf("find_tool section did not see deferred tool list: %s", systemPrompt)
	}

	// Wire tool specs carry a stub schema + hint for alpha, full schemas for beta and find_tool.
	specs := map[string]core.ToolSpec{}
	for _, sp := range req.Tools {
		specs[sp.Name] = sp
	}
	alphaSpec := specs["alpha"]
	if !strings.Contains(alphaSpec.Description, "Schema deferred") {
		t.Errorf("deferred tool description missing stub hint: %q", alphaSpec.Description)
	}
	if strings.Contains(string(alphaSpec.Schema), `"target"`) {
		t.Errorf("deferred wire schema leaked full properties: %s", alphaSpec.Schema)
	}
	if !strings.Contains(string(specs["beta"].Schema), `"target"`) {
		t.Errorf("non-deferred tool lost full schema: %s", specs["beta"].Schema)
	}
	if !strings.Contains(string(specs["find_tool"].Schema), `"intent"`) {
		t.Errorf("find_tool lost full schema: %s", specs["find_tool"].Schema)
	}

	// find_tool saw alpha's full schema and rendered guidance in env.DeferredTools.
	if len(find.sawDefs) != 1 || find.sawDefs[0].Name != "alpha" {
		t.Fatalf("env.DeferredTools = %+v, want only alpha", find.sawDefs)
	}
	if !strings.Contains(string(find.sawDefs[0].Schema), `"target"`) {
		t.Errorf("deferred definition missing full schema: %s", find.sawDefs[0].Schema)
	}
	if find.sawDefs[0].Guidance != "ALPHA_GUIDANCE_SECRET" {
		t.Errorf("deferred definition guidance = %q, want ALPHA_GUIDANCE_SECRET", find.sawDefs[0].Guidance)
	}

	// Both invalid calls include the deferred-schema recovery hint, and valid call succeeds directly.
	results := toolResults(sink, "alpha")
	if len(results) != 3 {
		t.Fatalf("got %d alpha results, want 3: %+v", len(results), results)
	}
	if !results[0].IsError || !strings.Contains(results[0].Text, `call find_tool with "alpha"`) {
		t.Errorf("schema-validation error missing deferred hint: %+v", results[0])
	}
	if !results[1].IsError || !strings.Contains(results[1].Text, `call find_tool with "alpha"`) {
		t.Errorf("prepare ErrInvalidArgs missing deferred hint: %+v", results[1])
	}
	if results[2].IsError || !strings.Contains(results[2].Text, "ok:hello") {
		t.Errorf("valid direct call failed: %+v", results[2])
	}
}

func TestDeferredToolsWildcardNeverDefersFindTool(t *testing.T) {
	for _, wildcard := range []string{"*", "all", "All", "ALL"} {
		t.Run(wildcard, func(t *testing.T) {
			find := &probeFindTool{}
			tr := scripted([]fakeResponse{{text: "ok"}})
			sink := &recordingSink{}
			opts := testOptions(t, tr, &echoTool{}, sink)
			opts.SystemPrompt = ""
			opts.Tools = map[string]core.Tool{
				"alpha":     guidedTool{name: "alpha", section: "ALPHA_GUIDE"},
				"beta":      guidedTool{name: "beta", section: "BETA_GUIDE"},
				"find_tool": find,
			}
			opts.ToolOrder = []string{"alpha", "beta", "find_tool"}
			opts.DeferredTools = []string{wildcard}

			s := newTestSession(t, opts)
			runSession(t, s, "wildcard")

			req := tr.Requests()[0]
			for _, sp := range req.Tools {
				switch sp.Name {
				case "find_tool":
					if strings.Contains(sp.Description, "Schema deferred") {
						t.Errorf("find_tool was deferred under wildcard %q", wildcard)
					}
				case "alpha", "beta":
					if !strings.Contains(sp.Description, "Schema deferred") {
						t.Errorf("%s was not deferred under wildcard %q", sp.Name, wildcard)
					}
				}
			}
		})
	}
}

type typedDeferredTool struct{}

func (typedDeferredTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "paged",
		Description: "Paged reader",
		Class:       core.ClassReadOnly,
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"offset": {"type": "integer"},
				"flag":   {"type": "boolean"},
				"tags":   {"type": "array", "items": {"type": "string"}}
			},
			"required": ["offset"],
			"additionalProperties": false
		}`),
	}
}

func (typedDeferredTool) Prepare(raw json.RawMessage, _ core.PrepareEnv) (core.Prepared, error) {
	var in struct {
		Offset int      `json:"offset"`
		Flag   bool     `json:"flag"`
		Tags   []string `json:"tags"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, core.InvalidArgsf("decode: %v", err)
	}
	return guidedPrepared{target: string(raw)}, nil
}

func (typedDeferredTool) Call(_ context.Context, prepared core.Prepared, _ core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{Text: "coerced:" + prepared.(guidedPrepared).target}, nil
}

func TestDeferredToolsCoerceStringifiedScalarAndArrayArgs(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "paged", Arguments: json.RawMessage(`{"offset":"2001","flag":"true","tags":"[\"a\",\"b\"]"}`)}}},
		{calls: []core.ToolCall{{CallID: "c2", Name: "paged", Arguments: json.RawMessage(`{"offset":"not-a-number"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{
		"paged":     typedDeferredTool{},
		"find_tool": &probeFindTool{},
	}
	opts.ToolOrder = []string{"paged", "find_tool"}
	opts.DeferredTools = []string{"*"}

	s := newTestSession(t, opts)
	runSession(t, s, "coerce deferred args")

	results := toolResults(sink, "paged")
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2: %+v", len(results), results)
	}
	if results[0].IsError || !strings.Contains(results[0].Text, `"offset":2001`) || !strings.Contains(results[0].Text, `"flag":true`) {
		t.Errorf("stringified deferred args did not coerce cleanly: %+v", results[0])
	}
	if !results[1].IsError || !strings.Contains(results[1].Text, "must be an integer") {
		t.Errorf("invalid non-integer string should still be rejected: %+v", results[1])
	}
}

type backgroundDeferredTool struct {
	sawBackground bool
}

func (b *backgroundDeferredTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "bgwork",
		Description: "Background-capable tool",
		Class:       core.ClassReadOnly,
		Background:  core.BackgroundAllowed,
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {"target": {"type": "string"}},
			"required": ["target"],
			"additionalProperties": false
		}`),
	}
}

func (b *backgroundDeferredTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	var in struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, core.InvalidArgsf("decode: %v", err)
	}
	b.sawBackground = env.Background
	return guidedPrepared{target: in.Target}, nil
}

func (b *backgroundDeferredTool) Call(_ context.Context, prepared core.Prepared, _ core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{Text: "bg:" + prepared.(guidedPrepared).target}, nil
}

func TestDeferredToolsCoerceStringifiedBackgroundArg(t *testing.T) {
	bg := &backgroundDeferredTool{}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{
			{CallID: "c1", Name: "bgwork", Arguments: json.RawMessage(`{"target":"hello","background":"true"}`)},
			{CallID: "c2", Name: "bgwork", Arguments: json.RawMessage(`{"target":"hello","background":"maybe"}`)},
		}},
		{text: "started"},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{
		"bgwork":    bg,
		"find_tool": &probeFindTool{},
	}
	opts.ToolOrder = []string{"bgwork", "find_tool"}
	opts.DeferredTools = []string{"*"}

	s := newTestSession(t, opts)
	runSession(t, s, "coerce background arg")

	results := toolResults(sink, "bgwork")
	if len(results) != 2 {
		t.Fatalf("got %d bgwork results, want 2: %+v", len(results), results)
	}
	byCall := make(map[string]*core.ToolResultRecord, len(results))
	for _, r := range results {
		byCall[r.CallID] = r
	}
	if r := byCall["c1"]; r == nil || r.IsError || r.Outcome != core.OutcomeStarted || !bg.sawBackground {
		t.Errorf("stringified background arg failed to launch background job (sawBackground=%v): %+v", bg.sawBackground, r)
	}
	if r := byCall["c2"]; r == nil || !r.IsError || !strings.Contains(r.Text, `call find_tool with "bgwork"`) {
		t.Errorf("invalid background arg missing deferred recovery hint: %+v", r)
	}
}

type countingDeferredTool struct {
	name             string
	promptRenderCnt  int
	sawDeferredInEnv int
}

func (c *countingDeferredTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        c.name,
		Description: "Counting tool",
		Class:       core.ClassReadOnly,
		Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (c *countingDeferredTool) PromptSection(prompt.Env) string {
	c.promptRenderCnt++
	return "COUNTING_GUIDE"
}

func (c *countingDeferredTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return guidedPrepared{target: c.name}, nil
}

func (c *countingDeferredTool) Call(_ context.Context, _ core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	c.sawDeferredInEnv = len(env.DeferredTools)
	return core.ToolResult{Text: "ok"}, nil
}

func TestDeferredToolDefsAreOnlyBuiltForFindTool(t *testing.T) {
	tool := &countingDeferredTool{name: "alpha"}
	find := &probeFindTool{}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "alpha", Arguments: json.RawMessage(`{}`)}}},
		{calls: []core.ToolCall{{CallID: "c2", Name: "find_tool", Arguments: json.RawMessage(`{"intent":"alpha"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.SystemPrompt = ""
	opts.Tools = map[string]core.Tool{
		"alpha":     tool,
		"find_tool": find,
	}
	opts.ToolOrder = []string{"alpha", "find_tool"}
	opts.DeferredTools = []string{"alpha"}

	s := newTestSession(t, opts)
	runSession(t, s, "only build deferred defs for find_tool")

	if tool.sawDeferredInEnv != 0 {
		t.Errorf("non-find_tool call received %d DeferredTools in ToolEnv, want 0", tool.sawDeferredInEnv)
	}
	if tool.promptRenderCnt != 1 {
		t.Errorf("deferred tool PromptSection rendered %d times (once for find_tool expected), want 1", tool.promptRenderCnt)
	}
	if len(find.sawDefs) != 1 || find.sawDefs[0].Name != "alpha" {
		t.Errorf("find_tool sawDefs = %+v, want [alpha]", find.sawDefs)
	}
}

type aliasedDeferredTool struct {
	typedDeferredTool
}

func (aliasedDeferredTool) NormalizeArgs(raw json.RawMessage) json.RawMessage {
	return json.RawMessage(strings.ReplaceAll(string(raw), `"line"`, `"offset"`))
}

func TestDeferredToolsCoerceArgsRenamedByNormalizer(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "paged", Arguments: json.RawMessage(`{"line":"42"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{
		"paged":     aliasedDeferredTool{},
		"find_tool": &probeFindTool{},
	}
	opts.ToolOrder = []string{"paged", "find_tool"}
	opts.DeferredTools = []string{"*"}

	s := newTestSession(t, opts)
	runSession(t, s, "coerce aliased deferred arg")

	results := toolResults(sink, "paged")
	if len(results) != 1 || results[0].IsError || !strings.Contains(results[0].Text, `"offset":42`) {
		t.Errorf("aliased deferred arg failed coercion after NormalizeArgs: %+v", results)
	}
}

func TestDeferredToolsMatchGlobsAndIgnoreMCPPatterns(t *testing.T) {
	find := &probeFindTool{}
	tr := scripted([]fakeResponse{{text: "ok"}})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.SystemPrompt = ""
	opts.Tools = map[string]core.Tool{
		"avenor_spawn":  guidedTool{name: "avenor_spawn", section: "SPAWN_GUIDE"},
		"avenor_status": guidedTool{name: "avenor_status", section: "STATUS_GUIDE"},
		"other_tool":    guidedTool{name: "other_tool", section: "OTHER_GUIDE"},
		"find_tool":     find,
	}
	opts.ToolOrder = []string{"avenor_spawn", "avenor_status", "other_tool", "find_tool"}
	opts.DeferredTools = []string{"avenor_*", "find_*", "avenor/*"}

	s := newTestSession(t, opts)
	runSession(t, s, "glob deferral")

	req := tr.Requests()[0]
	specs := make(map[string]core.ToolSpec, len(req.Tools))
	for _, sp := range req.Tools {
		specs[sp.Name] = sp
	}
	for _, name := range []string{"avenor_spawn", "avenor_status"} {
		if !strings.Contains(specs[name].Description, "Schema deferred") {
			t.Errorf("%q was not deferred by glob avenor_*", name)
		}
		if strings.Contains(string(specs[name].Schema), `"target"`) {
			t.Errorf("%q leaked full schema: %s", name, specs[name].Schema)
		}
	}
	if strings.Contains(specs["other_tool"].Description, "Schema deferred") {
		t.Errorf("other_tool should not match avenor_*")
	}
	if strings.Contains(specs["find_tool"].Description, "Schema deferred") {
		t.Errorf("find_tool must never be deferred even under find_*")
	}
}

func TestDeferredMatcherSharedGrammar(t *testing.T) {
	matcher := core.NewDeferredMatcher([]string{"  ", "avenor_*", "find_tool", "find_*", "avenor/sp*", "browse/*"})

	if !matcher.MatchTool("avenor_spawn") || !matcher.MatchTool("avenor_status") {
		t.Errorf("flat glob avenor_* did not match expected tools")
	}
	if matcher.MatchTool("read") || matcher.MatchTool("avenor/spawn") {
		t.Errorf("flat matcher should not match unrelated or MCP-qualified names")
	}
	if matcher.MatchTool("find_tool") {
		t.Errorf("find_tool must never match MatchTool")
	}
	if !matcher.HasMCP() {
		t.Fatal("HasMCP = false, want true")
	}
	if !matcher.MatchMCP("avenor/spawn") || !matcher.MatchMCP("browse/tabs") {
		t.Errorf("MatchMCP did not match expected qualified MCP tools")
	}
	if matcher.MatchMCP("avenor/status") || matcher.MatchMCP("other/tabs") {
		t.Errorf("MatchMCP matched non-matching qualified MCP tool")
	}
	if !matcher.MatchMCPServer("avenor") || !matcher.MatchMCPServer("browse") || matcher.MatchMCPServer("other") {
		t.Errorf("MatchMCPServer returned unexpected results")
	}

	all := core.NewDeferredMatcher([]string{" All "})
	if !all.MatchTool("read") || all.MatchTool("find_tool") || all.HasMCP() {
		t.Errorf("All matcher behaved unexpectedly: read=%v find_tool=%v hasMCP=%v",
			all.MatchTool("read"), all.MatchTool("find_tool"), all.HasMCP())
	}

	if err := core.ParseDeferredPattern("avenor/bad[glob").ValidateGlob(); err == nil {
		t.Errorf("ValidateGlob accepted malformed glob in MCP tool segment")
	}
}
