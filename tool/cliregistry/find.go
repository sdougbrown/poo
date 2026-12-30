package cliregistry

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/internal/tokenize"
)

// DefaultTopK is how many entries a search returns when nothing says
// otherwise.
const DefaultTopK = 8

// FindInstructions tell the decision model what the questions are.
const FindInstructions = "Each question names one tool and asks whether that tool fits the intent. " +
	"Answer yes when the tool does the work the intent asks for, and no when it does something else."

// FindTool searches the offered entries for the tools that fit an intent.
//
// When the session has a decision model, a search asks it one predicate
// question per entry. Without a decision model — or when the decision model
// fails — a search falls back to deterministic lexical and regex matching over
// names, descriptions, and argument names.
type FindTool struct {
	// offered reads the session's offering as it is now: one read is
	// one snapshot, so a search never names a call the session cannot
	// make — not after a server relaunched, and not from a build that
	// started no server.
	offered cli.Offerings
	// topK is how many entries a search returns. Zero means
	// DefaultTopK.
	topK int
}

// NewFind returns the tool that searches the entries the model can reach.
//
// The offering is the session's, read as it is now: the catalog's
// registered commands, which call_cli runs, and the MCP tools its
// servers listed, which call_mcp runs. Each hit names the tool that
// calls it, so the search never points the model at a call the
// session does not offer. A nil offering searches nothing.
func NewFind(offered cli.Offerings) *FindTool {
	return &FindTool{offered: offered}
}

// entriesFor returns one sorted snapshot of the session's searchable offerings:
// registered commands, MCP tools, and any deferred native session tools.
func (t *FindTool) entriesFor(env core.ToolEnv) []cli.Offered {
	var all []cli.Offered
	if t.offered != nil {
		all = append(all, t.offered()...)
	}
	for _, d := range env.DeferredTools {
		var schema map[string]any
		if len(d.Schema) > 0 {
			_ = json.Unmarshal(d.Schema, &schema)
		}
		all = append(all, cli.Offered{
			Name:        d.Name,
			Description: d.Description,
			Schema:      schema,
			Guidance:    d.Guidance,
			ReadOnly:    d.Class == core.ClassReadOnly,
		})
	}
	return sortOffered(all)
}

// sortOffered orders the entries by name, so two searches over the same
// offering return the same list. The list is a copy: a search never writes
// into the offering it was given.
func sortOffered(entries []cli.Offered) []cli.Offered {
	out := make([]cli.Offered, len(entries))
	copy(out, entries)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// WithTopK sets how many entries a search returns.
func (t *FindTool) WithTopK(k int) *FindTool {
	t.topK = k
	return t
}

// Spec describes the tool.
func (t *FindTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        FindToolName,
		Description: "Search available tools — deferred built-in tools, registered commands, and MCP tools — and load their argument schemas and usage guidance.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "intent": {"type": "string", "description": "Tool name(s), keywords, regex pattern, or what you want to do."}
  },
  "required": ["intent"]
,"additionalProperties":false}`),
		Class: core.ClassReadOnly,
	}
}

// The prompt section the tool brings.
//
// The catalog's own section says the catalog is behind a search. The tool
// adds how to search it and what a search costs.
//
//go:embed find.md
var findSectionText string

var findSection = prompt.MustCompile(FindToolName, findSectionText, func(env prompt.Env) any {
	return struct {
		HasDeferred bool
	}{HasDeferred: len(env.DeferredTools) > 0}
})

// PromptSection renders the tool's guidance.
func (t *FindTool) PromptSection(env prompt.Env) string { return findSection.Render(env) }

// findArgs are the tool's arguments.
type findArgs struct {
	// Intent is what the model wants to do.
	Intent string `json:"intent"`
}

// preparedFind is a validated find_tool call.
type preparedFind struct {
	// intent is what the model wants to do.
	intent string
}

// Summary describes the call for a human reader.
func (p *preparedFind) Summary() string { return p.intent }

// CanonicalKey returns the call's prepared input.
func (p *preparedFind) CanonicalKey() json.RawMessage {
	return jsonutil.Marshal(struct {
		Intent string `json:"intent"`
	}{p.intent})
}

// EvidenceArguments returns the arguments a decision model may see.
func (p *preparedFind) EvidenceArguments() json.RawMessage { return p.CanonicalKey() }

// Prepare validates the arguments.
func (t *FindTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	var a findArgs
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, core.InvalidArgsf("%s: %v", FindToolName, err)
	}
	a.Intent = strings.TrimSpace(a.Intent)
	if a.Intent == "" {
		return nil, core.InvalidArgsf("%s: intent must not be empty", FindToolName)
	}
	return &preparedFind{intent: a.Intent}, nil
}

// ranked is one entry with its ranking score.
type ranked struct {
	// entry is the offered entry.
	entry cli.Offered
	// probability is the decision model's probability that the entry fits,
	// or a lexical heuristic score when the search fell back to lexical
	// matching.
	probability float64
}

// Call searches the offering.
//
// When a decision model is available, one question per entry goes to it in a
// single logical decision and the best matches come back first. When no
// decision model is configured, or the decision model fails or returns
// malformed answers, the search falls back to deterministic lexical and regex
// matching so the session is never stranded.
func (t *FindTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	p, ok := in.(*preparedFind)
	if !ok {
		return core.ToolResult{}, fmt.Errorf("%s: prepared value is not a %s call", FindToolName, FindToolName)
	}
	entries := t.entriesFor(env)
	k := t.topK
	if k <= 0 {
		k = DefaultTopK
	}
	if len(entries) == 0 {
		return result(p.intent, entries, nil), nil
	}
	if env.Decider != nil {
		if hits, ok := t.decideRank(ctx, env.Decider, entries, p.intent, k); ok {
			return result(p.intent, entries, hits), nil
		}
	}
	return result(p.intent, entries, lexicalRank(entries, p.intent, k)), nil
}

// decideRank asks the decision model to score every offered entry.
func (t *FindTool) decideRank(ctx context.Context, decider decide.Decider, entries []cli.Offered, intent string, topK int) ([]ranked, bool) {
	// Two entries of different dispatchers may share a name, and a question
	// is identified by its entry: the identifier is the name unless another
	// entry already holds it.
	ids := questionIDs(entries)
	questions := make([]decide.Question, 0, len(entries))
	for i, entry := range entries {
		questions = append(questions, findQuestion(entry, ids[i], intent))
	}
	answers, err := decider.Decide(ctx, map[string]string{"intent": intent}, FindInstructions, questions)
	if err == nil {
		// A model that answered badly has not answered.
		err = decide.ValidateAnswers(questions, answers)
	}
	if err != nil {
		return nil, false
	}

	best := make([]ranked, 0, len(entries))
	for i, entry := range entries {
		probability, ok := answerFor(answers, ids[i])
		if !ok {
			continue
		}
		best = append(best, ranked{entry: entry, probability: probability})
	}
	sortRanked(best)
	if topK > len(best) {
		topK = len(best)
	}
	return best[:topK], true
}

func sortRanked(best []ranked) {
	sort.SliceStable(best, func(i, j int) bool {
		if best[i].probability != best[j].probability {
			return best[i].probability > best[j].probability
		}
		if best[i].entry.Name != best[j].entry.Name {
			return best[i].entry.Name < best[j].entry.Name
		}
		return best[i].entry.Dispatcher < best[j].entry.Dispatcher
	})
}

// findIntentFiller holds tool-search filler words beyond the shared English
// stop-word list in internal/tokenize. Keeping them local avoids stripping
// domain identifiers such as "tool" from code search surfaces.
var findIntentFiller = map[string]bool{
	"need": true, "tool": true, "tools": true, "use": true, "want": true,
}

func isWildcardIntent(intent string) bool {
	switch strings.ToLower(strings.TrimSpace(intent)) {
	case "*", ".*", "all", "list", "list all", "list tools", "all tools":
		return true
	}
	return false
}

func compileIntentRegex(intent string) *regexp.Regexp {
	if !strings.ContainsAny(intent, "|*?+[(^$") {
		return nil
	}
	re, err := regexp.Compile("(?i)" + intent)
	if err != nil {
		return nil
	}
	return re
}

// lexicalRank scores offered entries deterministically by name, regex,
// description, and schema property names.
func lexicalRank(entries []cli.Offered, intent string, topK int) []ranked {
	lowerIntent := strings.ToLower(strings.TrimSpace(intent))
	if isWildcardIntent(intent) && !exactNameBatch(entries, []string{lowerIntent}) {
		best := make([]ranked, 0, len(entries))
		for _, entry := range entries {
			best = append(best, ranked{entry: entry, probability: 0.5})
		}
		sortRanked(best)
		if topK > len(best) {
			topK = len(best)
		}
		return best[:topK]
	}

	batchNames := splitBatchNames(intent)
	rawTokens := tokenize.Words(intent)
	queryTokens := filterStopWords(rawTokens)
	re := compileIntentRegex(intent)

	best := make([]ranked, 0, len(entries))
	for _, entry := range entries {
		score := lexicalScore(entry, lowerIntent, batchNames, queryTokens, re)
		if score <= 0 {
			continue
		}
		best = append(best, ranked{entry: entry, probability: score})
	}
	sortRanked(best)
	// When the intent — or every comma/semicolon-separated item in it — names
	// an exact offered tool (for example "say" or "say, git_status"), return
	// only those exact matches instead of padding with low-score overlap.
	if len(batchNames) > 0 && exactNameBatch(entries, batchNames) {
		filtered := best[:0]
		for _, item := range best {
			if item.probability >= 0.95 {
				filtered = append(filtered, item)
			}
		}
		best = filtered
	}
	if topK > len(best) {
		topK = len(best)
	}
	return best[:topK]
}

func splitBatchNames(intent string) []string {
	fields := strings.FieldsFunc(intent, func(r rune) bool {
		return r == ',' || r == ';'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.ToLower(strings.TrimSpace(f))
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

func exactNameBatch(entries []cli.Offered, names []string) bool {
	offered := make(map[string]bool, len(entries))
	for _, entry := range entries {
		offered[strings.ToLower(entry.Name)] = true
	}
	for _, name := range names {
		if !offered[name] {
			return false
		}
	}
	return true
}

func lexicalScore(entry cli.Offered, lowerIntent string, batchNames, queryTokens []string, re *regexp.Regexp) float64 {
	lowerName := strings.ToLower(entry.Name)
	if lowerName == lowerIntent {
		return 1.0
	}

	best := 0.0
	for _, tok := range batchNames {
		if tok == lowerName {
			best = max(best, 0.95)
			break
		}
	}
	if re != nil {
		if re.MatchString(entry.Name) {
			best = max(best, 0.90)
		} else if re.MatchString(entry.Description) {
			best = max(best, 0.60)
		}
	}
	if len(lowerIntent) >= 2 && strings.Contains(lowerName, lowerIntent) {
		best = max(best, 0.85)
	}
	lowerDesc := strings.ToLower(entry.Description)
	if len(lowerIntent) >= 3 && strings.Contains(lowerDesc, lowerIntent) {
		best = max(best, 0.70)
	}

	if len(queryTokens) == 0 {
		return best
	}
	nameTokens := tokenize.Words(entry.Name)
	descTokens := tokenize.Words(entry.Description)
	argTokens := schemaPropertyTokens(entry.Schema)

	var matched float64
	for _, q := range queryTokens {
		switch {
		case hasExactToken(nameTokens, q):
			matched += 3.0
		case len(q) >= 3 && hasPrefixToken(nameTokens, q):
			matched += 2.0
		case hasExactToken(descTokens, q):
			matched += 1.5
		case len(q) >= 4 && hasPrefixToken(descTokens, q):
			matched += 1.0
		case hasExactToken(argTokens, q):
			matched += 0.75
		}
	}
	if matched > 0 {
		norm := matched / (float64(len(queryTokens)) * 3.0)
		if norm > 0.89 {
			norm = 0.89
		}
		best = max(best, norm)
	}
	return best
}

func filterStopWords(tokens []string) []string {
	filtered := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if !tokenize.IsStopWord(tok) && !findIntentFiller[tok] {
			filtered = append(filtered, tok)
		}
	}
	if len(filtered) == 0 {
		return tokens
	}
	return filtered
}

func schemaPropertyTokens(schema map[string]any) []string {
	props, ok := schema["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return nil
	}
	var out []string
	for name := range props {
		out = append(out, tokenize.Words(name)...)
	}
	return out
}

func hasExactToken(tokens []string, want string) bool {
	return slices.Contains(tokens, want)
}

func hasPrefixToken(tokens []string, want string) bool {
	for _, tok := range tokens {
		if strings.HasPrefix(tok, want) || (len(tok) >= 3 && strings.HasPrefix(want, tok)) {
			return true
		}
	}
	return false
}

// questionIDs returns the identifier each entry's question is asked under.
//
// The name identifies the entry, and two entries of different dispatchers may
// share one: the second is asked under the dispatcher's own name, so the
// answers tell the two apart and each hit still reads by its own name. A
// server may list the same tool name more than once — the list is the
// server's own, and nothing dedups it — so a further collision takes the
// first numbered form that is free: every question keeps an identifier of
// its own, in the order the entries already hold.
func questionIDs(entries []cli.Offered) []string {
	ids := make([]string, len(entries))
	seen := make(map[string]bool, len(entries))
	for i, entry := range entries {
		id := entry.Name
		if seen[id] {
			id = entry.Dispatcher + ":" + entry.Name
		}
		for n := 2; seen[id]; n++ {
			id = fmt.Sprintf("%s#%d", entry.Dispatcher+":"+entry.Name, n)
		}
		seen[id] = true
		ids[i] = id
	}
	return ids
}

// findQuestion asks whether one entry fits the intent.
//
// The question names the entry the way the model writes it, and says what
// calls it: a model that answered for the wrong dispatcher would still have
// chosen the same tool.
func findQuestion(entry cli.Offered, id, intent string) decide.Question {
	invocation := "It is called directly as a native tool."
	if entry.Dispatcher != "" {
		invocation = fmt.Sprintf("It is called with %s.", entry.Dispatcher)
	}
	return decide.Question{
		ID: id,
		Instructions: fmt.Sprintf("Does %q fit this intent? The intent is %q. The tool: %s %s",
			entry.Name, intent, entry.Description, invocation),
		Kind: decide.Predicate{
			True:  "the tool does what the intent asks for",
			False: "the tool does something else",
		},
	}
}

// answerFor returns the probability that an entry fits.
func answerFor(answers []decide.Answer, id string) (float64, bool) {
	for _, answer := range answers {
		if answer.ID == id {
			return answer.Probabilities["true"], true
		}
	}
	return 0, false
}

// result renders the entries a search found.
//
// The list carries what the model needs to make the call itself: the name,
// what the tool does, the schema of its arguments, and the tool that calls
// it. A hit that named only the entry would leave the model to guess between
// call_cli and call_mcp.
func result(intent string, entries []cli.Offered, hits []ranked) core.ToolResult {
	total := len(entries)
	var b strings.Builder
	if len(hits) == 0 {
		fmt.Fprintf(&b, "0 of %d tools fit %q.", total, intent)
		if total > 0 && total <= 20 {
			names := make([]string, 0, total)
			for _, e := range entries {
				names = append(names, e.Name)
			}
			fmt.Fprintf(&b, " Available tools: %s.", strings.Join(names, ", "))
		} else if total > 20 {
			b.WriteString(" Try different keywords, a tool name, or a regex pattern.")
		}
	} else {
		fmt.Fprintf(&b, "%d of %d tools fit %q, best first:\n", len(hits), total, intent)
		for _, r := range hits {
			if r.entry.Dispatcher == "" {
				fmt.Fprintf(&b, "%s%s: %s\n  args: %s\n  call it directly as tool %q.\n",
					r.entry.Name, r.entry.Hint(), r.entry.Description, string(jsonutil.Marshal(r.entry.Schema)),
					r.entry.Name)
				if r.entry.Guidance != "" {
					fmt.Fprintf(&b, "  guidance:\n%s\n", r.entry.Guidance)
				}
				continue
			}
			fmt.Fprintf(&b, "%s%s: %s\n  args: %s\n  call it with %s, passing %q as %q.\n",
				r.entry.Name, r.entry.Hint(), r.entry.Description, string(jsonutil.Marshal(r.entry.Schema)),
				r.entry.Dispatcher, r.entry.Name, r.entry.Argument)
		}
	}

	structured, err := json.Marshal(struct {
		Intent  string  `json:"intent"`
		Total   int     `json:"total"`
		Results []found `json:"results"`
	}{intent, total, foundEntries(hits)})
	if err != nil {
		structured = []byte("{}")
	}
	return core.ToolResult{Text: strings.TrimRight(b.String(), "\n"), Structured: structured}
}

// found is one entry of a search's structured result.
type found struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Probability float64        `json:"probability"`
	Schema      map[string]any `json:"schema"`
	Guidance    string         `json:"guidance,omitempty"`
	Dispatcher  string         `json:"dispatcher,omitempty"`
	Argument    string         `json:"argument,omitempty"`
	ReadOnly    bool           `json:"read_only,omitempty"`
	Destructive bool           `json:"destructive,omitempty"`
}

// foundEntries renders the search's entries for the structured result.
func foundEntries(hits []ranked) []found {
	out := make([]found, 0, len(hits))
	for _, r := range hits {
		out = append(out, found{
			Name:        r.entry.Name,
			Description: r.entry.Description,
			Probability: r.probability,
			Schema:      r.entry.Schema,
			Guidance:    r.entry.Guidance,
			Dispatcher:  r.entry.Dispatcher,
			Argument:    r.entry.Argument,
			ReadOnly:    r.entry.ReadOnly,
			Destructive: r.entry.Destructive,
		})
	}
	return out
}
