package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
)

// DefaultDiscoveryTTL is how long a cached discovery result stays
// fresh.
const DefaultDiscoveryTTL = 10 * time.Minute

// DefaultProbeTimeout bounds one probe.
const DefaultProbeTimeout = 5 * time.Second

// The shapes an endpoint may serve.
const (
	// shapeOpenAI is the OpenAI-compatible model list.
	shapeOpenAI = "openai"
	// shapeLlamaCPP is llama.cpp's server props.
	shapeLlamaCPP = "llamacpp"
	// shapeOllama is Ollama's model show.
	shapeOllama = "ollama"
	// shapeCLI is a command-backed provider's own probe.
	shapeCLI = "cli"
)

// Discovered is what an endpoint reported about one model.
type Discovered struct {
	// ModelID is the id the endpoint calls the model.
	ModelID string `json:"model_id"`
	// API is the wire API the endpoint speaks, when the probe knows it.
	API core.API `json:"api,omitempty"`
	// ContextLimit is the model's context window. Zero means unknown.
	ContextLimit int `json:"context_limit,omitempty"`
	// InputLimit is the largest prompt the endpoint accepts. Zero means
	// unknown.
	InputLimit int `json:"input_limit,omitempty"`
	// MaxOutput is the most tokens the model writes in one response. Zero
	// means unknown.
	MaxOutput int `json:"max_output,omitempty"`
	// PrefixCache reports whether the endpoint caches prompt prefixes.
	// Nil means unknown.
	PrefixCache *bool `json:"prefix_cache,omitempty"`
	// Tools is how the model makes tool calls. Empty means unknown.
	Tools core.ToolsMode `json:"tools,omitempty"`
	// Reasoning is how the model's reasoning is controlled. Nil means
	// unknown.
	Reasoning *core.ReasoningControl `json:"reasoning,omitempty"`
	// ReasoningLevels are the reasoning levels the model accepts, lowest
	// first. Empty means unknown.
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`
	// Inputs are the modalities the model reads. Empty means unknown.
	Inputs []core.Modality `json:"inputs,omitempty"`
}

// discovery is what the probes found.
type discovery struct {
	// models holds each endpoint's models, by endpoint name.
	models map[string]map[string]Discovered
	// shapes names the shape that answered for each endpoint.
	shapes map[string]string
	// fetched holds when each endpoint was probed.
	fetched map[string]time.Time
	// fetchedAt is when the probes ran.
	fetchedAt time.Time
}

// Refresh merges the discovery layer, probing the endpoints whose
// cached result has gone stale.
//
// The cached result of an endpoint that was probed recently is used as
// it is, so a catalog that is built often does not ask the endpoints
// again on every run.
func (c *Catalog) Refresh(ctx context.Context) error {
	return c.refresh(ctx, c.endpointNames(), false, false)
}

// Reprobe probes every endpoint and merges the discovery layer, whatever
// the cache says.
//
// The wire's models/list reprobes when its caller asks for a refresh.
// That ask lands here, not at Refresh, which trusts a cache that is
// still fresh.
func (c *Catalog) Reprobe(ctx context.Context) error {
	return c.refresh(ctx, c.endpointNames(), true, false)
}

// ReprobeEndpoint probes one endpoint and merges its discovery layer, whatever
// the cache says.
//
// A caller that has just given an endpoint its credential asks this one, not
// Reprobe: the models a key just bought are worth learning, and the endpoints the
// operator was already running are not worth asking again at that moment.
func (c *Catalog) ReprobeEndpoint(ctx context.Context, name string) error {
	endpoint, ok := c.endpoints[name]
	if !ok {
		return nil
	}
	if endpoint.SkipProbe {
		return nil
	}
	return c.refresh(ctx, []string{name}, true, false)
}

// refresh probes the endpoints it names and merges the discovery layer.
//
// A probe that fails falls back to the cached result, and then to what the layers
// declare, with a warning. The refresh never fails over a probe: only the role
// check decides whether a model the catalog cannot resolve is an error.
//
// The cache is saved with what the endpoints it did not ask about still say, so
// a probe of one endpoint does not erase another's answer.
func (c *Catalog) refresh(ctx context.Context, names []string, force, scoped bool) error {
	cache := c.cache()
	cached, loadErr := cache.load()
	if loadErr != nil {
		c.warn("the discovery cache could not be read",
			slog.Any("error", loadErr))
	}
	now := time.Now()
	found := &discovery{
		models:    map[string]map[string]Discovered{},
		shapes:    map[string]string{},
		fetched:   map[string]time.Time{},
		fetchedAt: now,
	}
	asked := make(map[string]bool, len(names))
	updated := make(map[string]cacheEndpoint)
	removed := make(map[string]bool)
	for _, name := range names {
		asked[name] = true
		endpoint := c.endpoints[name]
		if !force {
			if models, shape, fetchedAt, ok := cache.fresh(cached, name); ok {
				found.models[name] = models
				found.shapes[name] = shape
				found.fetched[name] = fetchedAt
				continue
			}
		}
		models, shape, probeErr := c.probeEndpoint(ctx, endpoint, c.modelsForEndpoint(name))
		if probeErr != nil {
			c.warn("the endpoint could not be probed",
				slog.String("endpoint", name),
				slog.Any("error", probeErr))
			cachedModels, cachedShape, fetchedAt, ok := cache.stale(cached, name)
			if !ok {
				continue
			}
			c.warn("the endpoint falls back to the cached result",
				slog.String("endpoint", name))
			models, shape = cachedModels, cachedShape
			found.fetched[name] = fetchedAt
		} else {
			found.fetched[name] = now
			result := cacheEndpoint{FetchedAt: now, Shape: shape, Models: models}
			if len(models) == 0 && shape != shapeCLI {
				if scoped {
					updated[name] = result
				} else {
					removed[name] = true
				}
				continue
			}
			updated[name] = result
		}
		if len(models) == 0 && shape != shapeCLI {
			continue
		}
		found.models[name] = models
		found.shapes[name] = shape
	}
	// An endpoint this refresh did not ask about keeps what the cache already
	// said about it: the cache is one file for every endpoint, and a probe of one
	// is not a statement about the others. The names are the ones a build reads
	// the cache through, so the two readers of the file cannot disagree about
	// which endpoints it describes.
	for _, name := range c.endpointNames() {
		if asked[name] {
			continue
		}
		models, shape, fetchedAt, ok := cache.stale(cached, name)
		if !ok {
			continue
		}
		found.models[name] = models
		found.shapes[name] = shape
		found.fetched[name] = fetchedAt
	}
	if c.cacheTestHook != nil {
		c.cacheTestHook("after-probe")
	}
	c.applyDiscovery(found)
	if scoped {
		if loadErr == nil && len(updated) != 0 {
			if err := cache.saveUpdates(now, updated); err != nil {
				c.warn("the discovery cache could not be updated", slog.Any("error", err))
			}
		}
		return nil
	}
	if err := cache.save(now, updated, removed); err != nil {
		c.warn("the discovery cache could not be written",
			slog.Any("error", err))
	}
	return nil
}

// applyDiscovery merges the discovery layer into the catalog.
func (c *Catalog) applyDiscovery(found *discovery) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, endpoint := range sortedKeys(found.models) {
		models := found.models[endpoint]
		// A CLI returns its complete list. Keep declarations, but retire
		// discovery-only entries missing from the replacement snapshot.
		if found.shapes[endpoint] == shapeCLI {
			for name, e := range c.entries {
				if e.endpoint != endpoint {
					continue
				}
				if _, ok := models[e.modelID]; ok {
					continue
				}
				e.discovery = core.ModelInfo{}
				if e.discoveryOnly {
					delete(c.entries, name)
					delete(c.modelIndex, modelRef{endpoint: endpoint, modelID: e.modelID})
				}
			}
		}
		for _, id := range sortedModelIDs(models) {
			model := models[id]
			e := c.entryForModel(endpoint, id)
			if e == nil {
				// A model no layer declared is named for where it is served from, the way a
				// models file names one: two endpoints can serve one id, and a role that names
				// the bare id could not say which it meant.
				name := endpoint + "/" + id
				if _, taken := c.entries[name]; taken {
					continue
				}
				e = &entry{
					discoveryOnly: true,
					name:          name,
					endpoint:      endpoint,
					modelID:       id,
				}
				// A discovered model is dressed by the family rule its id
				// matches, the way a declared one is: the list says which
				// models exist, and the curated layer says what they are.
				e.curated, e.notes = c.curated.forModel(id)
				c.entries[name] = e
				c.modelIndex[modelRef{endpoint: endpoint, modelID: id}] = e
			}
			e.discovery = discoveredLayer(model, c.endpoints[endpoint].Endpoint)
		}
	}
}

// endpointNames returns the names of the endpoints the catalog probes,
// sorted.
//
// The endpoints a probe asks are the ones the catalog offers: the models file's —
// which carries the built-in providers' record — and the settings'. An endpoint
// whose models are declared rather than listed is not asked: a probe would send a
// request the endpoint has no list to answer.
func (c *Catalog) endpointNames() []string {
	var names []string
	for name := range c.declared() {
		// The flag is read from the endpoint the catalog built, which is
		// where the settings and the models file meet.
		if c.endpoints[name].SkipProbe {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// declared returns the endpoints a layer declared, by name.
func (c *Catalog) declared() map[string]bool {
	names := make(map[string]bool, len(c.opts.Settings.Endpoints)+len(c.opts.File.Endpoints))
	for name := range c.opts.Settings.Endpoints {
		names[name] = true
	}
	for name := range c.opts.File.Endpoints {
		names[name] = true
	}
	return names
}

// modelsForEndpoint returns the ids of the models the operator named for an
// endpoint, in the settings or in the models file.
func (c *Catalog) modelsForEndpoint(endpoint string) []string {
	var ids []string
	seen := map[string]bool{}
	for _, declared := range []map[string]ModelSettings{c.opts.Settings.Models, c.opts.File.Models} {
		for _, model := range declared {
			if model.Endpoint != endpoint || model.ModelID == "" {
				continue
			}
			if seen[model.ModelID] {
				continue
			}
			seen[model.ModelID] = true
			ids = append(ids, model.ModelID)
		}
	}
	sort.Strings(ids)
	return ids
}

// probeEndpoint asks an endpoint what it serves.
//
// The three shapes are asked in turn and their answers are combined: the
// OpenAI-compatible list gives the model ids, llama.cpp's props give
// the server's context and chat template, and Ollama's show gives a
// model's own context, template and capabilities. A shape the endpoint
// does not serve is skipped.
//
// A model's own answer wins over the server's: Ollama's context length
// is the model's, the model list's max_model_len is the model's, and
// llama.cpp's n_ctx is the server's, which is what is left when the
// model says nothing.
func (c *Catalog) probeEndpoint(ctx context.Context, endpoint Endpoint, modelIDs []string) (map[string]Discovered, string, error) {
	if c.commandBacked(endpoint) {
		if c.opts.ProbeCLI == nil {
			return nil, "", nil
		}
		models, err := c.opts.ProbeCLI(ctx, endpoint)
		if err != nil {
			return nil, "", err
		}
		return models, shapeCLI, nil
	}
	client := c.opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: c.probeTimeout()}
	}
	// The three shapes share one budget, so an endpoint that does not
	// answer costs one timeout and not three.
	ctx, cancel := context.WithTimeout(ctx, c.probeTimeout())
	defer cancel()
	key := c.endpointKey(endpoint)
	list, err := c.probeOpenAI(ctx, client, endpoint, key)
	if err != nil {
		return nil, "", err
	}
	props, err := c.probeLlamaCPP(ctx, client, endpoint, key)
	if err != nil {
		return nil, "", err
	}
	shown, local, err := c.probeOllama(ctx, client, endpoint, key, c.probeIDs(modelIDs, list))
	if err != nil {
		return nil, "", err
	}

	shape := ""
	switch {
	case len(list) > 0:
		shape = shapeOpenAI
	case props != nil:
		shape = shapeLlamaCPP
	case len(shown) > 0:
		shape = shapeOllama
	}
	if shape == "" {
		return nil, "", nil
	}

	models := map[string]Discovered{}
	for _, id := range c.probeIDs(modelIDs, list) {
		models[id] = Discovered{ModelID: id}
	}
	for id, item := range list {
		model, ok := models[id]
		if !ok {
			model = Discovered{ModelID: id}
		}
		if model.ContextLimit == 0 {
			model.ContextLimit = item.ContextLimit
		}
		if model.InputLimit == 0 {
			model.InputLimit = item.InputLimit
		}
		if model.MaxOutput == 0 {
			model.MaxOutput = item.MaxOutput
		}
		if model.PrefixCache == nil {
			model.PrefixCache = item.PrefixCache
		}
		if model.Tools == "" {
			model.Tools = item.Tools
		}
		if model.Reasoning == nil {
			model.Reasoning = item.Reasoning
		}
		if len(model.ReasoningLevels) == 0 {
			model.ReasoningLevels = item.ReasoningLevels
		}
		if len(model.Inputs) == 0 {
			model.Inputs = item.Inputs
		}
		models[id] = model
	}
	for id, item := range shown {
		model, ok := models[id]
		if !ok {
			model = Discovered{ModelID: id}
		}
		if item.ContextLimit > 0 {
			model.ContextLimit = item.ContextLimit
		}
		if item.PrefixCache != nil {
			model.PrefixCache = item.PrefixCache
		}
		if item.Tools != "" {
			model.Tools = item.Tools
		}
		if item.Reasoning != nil {
			model.Reasoning = item.Reasoning
		}
		if len(model.ReasoningLevels) == 0 {
			model.ReasoningLevels = item.ReasoningLevels
		}
		models[id] = model
	}
	if props != nil {
		for id, model := range models {
			if model.ContextLimit == 0 {
				model.ContextLimit = props.nCtx
			}
			if model.PrefixCache == nil {
				model.PrefixCache = props.cachePrompt
			}
			if model.Reasoning == nil {
				model.Reasoning = templateReasoning(props.template)
			}
			models[id] = model
		}
	}
	// The loaded windows apply to every model, not only the ones the show
	// limit let the probe ask about.
	if len(shown) > 0 {
		c.applyLoadedWindows(ctx, client, endpoint, key, models, local)
	}
	return models, shape, nil
}

func (c *Catalog) commandBacked(endpoint Endpoint) bool {
	if endpoint.Command != "" || endpoint.API == core.APICLIAgent {
		return true
	}
	for _, declared := range []map[string]ModelSettings{c.opts.Settings.Models, c.opts.File.Models} {
		for _, model := range declared {
			if model.Endpoint == endpoint.Name && model.API == core.APICLIAgent {
				return true
			}
		}
	}
	return false
}

// RefreshCommandBacked refreshes missing or stale CLI results.
func (c *Catalog) RefreshCommandBacked(ctx context.Context) error {
	return c.RefreshCommandBackedEndpoints(ctx, c.endpointNames())
}

// RefreshCommandBackedEndpoints limits discovery to the named CLI endpoints.
func (c *Catalog) RefreshCommandBackedEndpoints(ctx context.Context, names []string) error {
	var asked []string
	for _, name := range names {
		if endpoint, ok := c.endpoints[name]; ok && !endpoint.SkipProbe && c.commandBacked(endpoint) {
			asked = append(asked, name)
		}
	}
	if len(asked) == 0 {
		c.applyCached()
		return nil
	}
	return c.refresh(ctx, asked, false, true)
}

// probeIDs returns the model ids the Ollama probe asks about.
//
// The ids the settings name, then the ids the model list gave, deduplicated.
// Every id the list named is asked about: a list is a server's own word
// on what it serves, and a model left unasked arrives as a bare id with no
// context window and no capabilities, which is a worse answer than not listing
// it. The requests are bounded by the list itself, which is the set the server
// says it has.
func (c *Catalog) probeIDs(modelIDs []string, list map[string]Discovered) []string {
	seen := make(map[string]bool, len(modelIDs)+len(list))
	out := make([]string, 0, len(modelIDs)+len(list))
	for _, id := range modelIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, id := range sortedModelIDs(list) {
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// tokenCount is a token budget as a model list reports it.
//
// Gateways write the same number as 128000, 128000.0, 1e5, "128000" or
// null. The count reads all of them, and anything that is not a whole
// number of tokens, such as a negative, a fraction, text or a value past
// what a context window can be, reads as zero, which means unknown. One
// odd field costs that field, not the whole list.
type tokenCount int

// UnmarshalJSON reads a token budget, and never fails.
func (n *tokenCount) UnmarshalJSON(data []byte) error {
	*n = 0
	text := strings.TrimSpace(string(data))
	if unquoted, err := strconv.Unquote(text); err == nil {
		text = strings.TrimSpace(unquoted)
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || value < 1 || value > math.MaxInt32 || value != math.Trunc(value) {
		return nil
	}
	*n = tokenCount(value)
	return nil
}

// probeOpenAI reads the OpenAI-compatible model list.
//
// The shape every OpenAI-compatible endpoint serves is
// {"data":[{"id":"...","max_model_len":32768}]}. A gateway that knows its
// models better says more in the same place, and the probe reads what is
// there: capabilities for the tools and the reasoning, modalities for the
// inputs, and the token budgets in whichever shape the gateway uses:
//
//   - an opencode limit object, {"limit":{"context":N,"input":N,"output":N}};
//   - LiteLLM's max_input_tokens and max_output_tokens;
//   - OpenRouter's context_length and top_provider, which carries its own
//     context_length and max_completion_tokens;
//   - vLLM's max_model_len;
//   - the official DeepSeek API's top-level names for the same fields:
//     context_window, input_modalities and effort.supported_levels.
//
// The output limit is the first of limit.output, max_output_tokens,
// top_provider.max_completion_tokens and the top-level max_completion_tokens
// the official DeepSeek API and Baseten name. The context limit is the
// first of limit.context, context_length, top_provider.context_length,
// max_model_len and context_window. The input limit is the largest prompt
// the endpoint takes, which can be under the context: the first of
// limit.input and max_input_tokens. The input modalities are the first of
// input_modalities and modalities.input, and the effort levels the first
// of effort.supported_levels and capabilities.reasoning.effort. A field
// the endpoint does not send stays unknown. A server that does not serve
// the list answers with an error, and the probe reports that the shape is
// not there.
func (c *Catalog) probeOpenAI(ctx context.Context, client *http.Client, endpoint Endpoint, key string) (map[string]Discovered, error) {
	body, err := c.get(ctx, client, openAIBase(endpoint.Endpoint)+"/models", endpoint, key)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var list struct {
		Data []struct {
			ID              string     `json:"id"`
			MaxModelLen     tokenCount `json:"max_model_len"`
			MaxInputTokens  tokenCount `json:"max_input_tokens"`
			MaxOutputTokens tokenCount `json:"max_output_tokens"`
			ContextLength   tokenCount `json:"context_length"`
			PrefixCaching   *bool      `json:"prefix_caching"`
			Limit           struct {
				Context tokenCount `json:"context"`
				Input   tokenCount `json:"input"`
				Output  tokenCount `json:"output"`
			} `json:"limit"`
			TopProvider struct {
				ContextLength       tokenCount `json:"context_length"`
				MaxCompletionTokens tokenCount `json:"max_completion_tokens"`
			} `json:"top_provider"`
			// The official DeepSeek API and Baseten name the completion cap
			// at the entry's top level.
			MaxCompletionTokens tokenCount `json:"max_completion_tokens"`
			Capabilities        struct {
				Tools struct {
					Supported *bool `json:"supported"`
				} `json:"tools"`
				Reasoning struct {
					Effort []string `json:"effort"`
				} `json:"reasoning"`
			} `json:"capabilities"`
			Modalities struct {
				Input []string `json:"input"`
			} `json:"modalities"`
			// The official DeepSeek API's own words for the same fields,
			// at the entry's top level.
			ContextWindow   tokenCount `json:"context_window"`
			InputModalities []string   `json:"input_modalities"`
			Effort          struct {
				SupportedLevels []string `json:"supported_levels"`
			} `json:"effort"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("catalog: the model list is not readable: %w", err)
	}
	out := map[string]Discovered{}
	for _, item := range list.Data {
		if item.ID == "" {
			continue
		}
		reasoning := item.Capabilities.Reasoning.Effort
		if len(item.Effort.SupportedLevels) > 0 {
			// The official DeepSeek API names the levels at the entry's top
			// level, and its effort parameter takes one of them.
			reasoning = item.Effort.SupportedLevels
		}
		inputs := item.Modalities.Input
		if len(item.InputModalities) > 0 {
			inputs = item.InputModalities
		}
		model := Discovered{
			ModelID:     item.ID,
			InputLimit:  int(cmp.Or(item.Limit.Input, item.MaxInputTokens)),
			MaxOutput:   int(cmp.Or(item.Limit.Output, item.MaxOutputTokens, item.TopProvider.MaxCompletionTokens)),
			PrefixCache: item.PrefixCaching,
			Inputs:      modalities(inputs),
		}
		if len(reasoning) > 0 {
			// The model takes a level as the effort parameter, and the levels
			// are the ones the list named.
			model.Reasoning = &core.ReasoningControl{
				Mode:  core.ReasoningEffort,
				Param: core.ReasoningPathEffort,
			}
			model.ReasoningLevels = reasoning
		}
		// The limit object wins when the list carries one; max_model_len is
		// the plain shape's answer, read only when nothing else names the
		// context.
		model.ContextLimit = int(cmp.Or(item.Limit.Context, item.ContextLength, item.TopProvider.ContextLength, item.MaxModelLen, item.ContextWindow))
		if model.MaxOutput == 0 && item.MaxCompletionTokens > 0 {
			model.MaxOutput = int(item.MaxCompletionTokens)
		}
		if item.Capabilities.Tools.Supported != nil {
			model.Tools = core.ToolsNone
			if *item.Capabilities.Tools.Supported {
				model.Tools = core.ToolsNative
			}
		}
		out[item.ID] = model
	}
	return out, nil
}

// llamaProps is what llama.cpp's server reports.
type llamaProps struct {
	// nCtx is the server's context window.
	nCtx int
	// cachePrompt reports whether the server caches the prompt.
	cachePrompt *bool
	// template is the server's chat template.
	template string
}

// probeLlamaCPP reads llama.cpp's server props.
//
// The shape is {"default_generation_settings":{"n_ctx":32768,
// "cache_prompt":true},"chat_template":"..."}. A server that does not
// serve the props answers with an error, and the probe reports that the
// shape is not there.
func (c *Catalog) probeLlamaCPP(ctx context.Context, client *http.Client, endpoint Endpoint, key string) (*llamaProps, error) {
	body, err := c.get(ctx, client, serverRoot(endpoint.Endpoint)+"/props", endpoint, key)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var props struct {
		DefaultGenerationSettings struct {
			NCtx        int   `json:"n_ctx"`
			CachePrompt *bool `json:"cache_prompt"`
		} `json:"default_generation_settings"`
		ChatTemplate string `json:"chat_template"`
	}
	if err := json.Unmarshal(body, &props); err != nil {
		return nil, fmt.Errorf("catalog: the server props are not readable: %w", err)
	}
	out := &llamaProps{
		nCtx:        props.DefaultGenerationSettings.NCtx,
		cachePrompt: props.DefaultGenerationSettings.CachePrompt,
		template:    props.ChatTemplate,
	}
	return out, nil
}

// probeOllama asks Ollama about the models it serves.
//
// The shape is Ollama's show endpoint: {"template":"...",
// "model_info":{"gemma3.context_length":131072},
// "capabilities":["completion","tools"]}. A server that does not serve
// it answers with an error, and the probe reports that the shape is not
// there.
//
// One model is one request, so a long list is a long fan-out: a fixed pool of
// showWorkers asks about as many ids as one probe's budget serves, and a local
// server answering a handful of requests together is unbothered. A model whose
// show fails costs that model its own fields and nothing else — the list already
// said the model is there — and only a probe that learned nothing about any id
// reports an error, which is what falls back to the cache.
//
// It also returns the ids of local models whose window no setting on the server
// fixes, so only the loaded window from /api/ps can settle it.
func (c *Catalog) probeOllama(ctx context.Context, client *http.Client, endpoint Endpoint, key string, modelIDs []string) (map[string]Discovered, []string, error) {
	if len(modelIDs) > showLimit {
		modelIDs = modelIDs[:showLimit]
	}
	out := map[string]Discovered{}
	var (
		mu      sync.Mutex
		failed  error
		asked   int
		missing bool
		// local holds the ids whose window only loading them settles.
		local []string
	)
	// The queue holds every id before the workers start, so a worker that stops early
	// — the shape is not served, so nothing more is worth asking — cannot leave the
	// feeder blocked on an id no one will read. Waiting that out would cost the probe's
	// whole budget on an endpoint that answered at once.
	ids := make(chan string, len(modelIDs))
	workers := sync.WaitGroup{}
	for range min(showWorkers, len(modelIDs)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for id := range ids {
				mu.Lock()
				stop := missing
				mu.Unlock()
				if stop {
					// The shape is not served at all: asking about the rest would
					// be one refusal per id.
					return
				}
				body, err := c.post(ctx, client, serverRoot(endpoint.Endpoint)+"/api/show",
					map[string]string{"model": id}, endpoint, key)
				mu.Lock()
				asked++
				if err != nil {
					if isNotFound(err) {
						// The server does not serve the show shape. One id's answer
						// settles it for the probe, and the list's own fields stand.
						missing = true
						mu.Unlock()
						return
					}
					if failed == nil {
						failed = err
					}
					mu.Unlock()
					continue
				}
				mu.Unlock()
				var show struct {
					Template     string         `json:"template"`
					ModelInfo    map[string]any `json:"model_info"`
					Capabilities []string       `json:"capabilities"`
					Details      map[string]any `json:"details"`
					RemoteHost   string         `json:"remote_host"`
					// ServingContextLength is the window an explicit
					// server or model setting fixes. Zero means unknown.
					ServingContextLength int `json:"serving_context_length"`
				}
				if err := json.Unmarshal(body, &show); err != nil {
					mu.Lock()
					if failed == nil {
						failed = fmt.Errorf("catalog: the model show is not readable: %w", err)
					}
					mu.Unlock()
					continue
				}
				model := Discovered{ModelID: id}
				model.ContextLimit = cmp.Or(show.ServingContextLength, contextLength(show.ModelInfo))
				if hasCapability(show.Capabilities, "tools") {
					model.Tools = core.ToolsNative
				}
				if reasoning := templateReasoning(show.Template); reasoning != nil {
					model.Reasoning = reasoning
				} else if hasCapability(show.Capabilities, "thinking") {
					// The capability names a model that thinks. The OpenAI-
					// compatible wire controls the thinking with the effort
					// parameter. Its off word is none: the endpoint does not
					// read the chat template's enable_thinking switch.
					model.Reasoning = &core.ReasoningControl{
						Mode:  core.ReasoningEffort,
						Param: core.ReasoningPathEffort,
					}
					model.ReasoningLevels = []string{"none", "low", "medium", "high"}
				}
				mu.Lock()
				out[id] = model
				if show.ServingContextLength == 0 && show.RemoteHost == "" && show.Details["format"] == "gguf" {
					local = append(local, id)
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, id := range modelIDs {
		select {
		case ids <- id:
		case <-ctx.Done():
			break feed
		}
	}
	close(ids)
	workers.Wait()
	if len(out) == 0 && !missing && failed != nil {
		// Not one model was described: the probe learned nothing about this
		// endpoint's show, which is the failure the caller falls back over.
		return nil, nil, failed
	}
	return out, local, nil
}

// windowConfigured reports whether the settings or the models file fix the
// context window of every model declared for this id at the endpoint.
func (c *Catalog) windowConfigured(endpoint, id string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	declared := false
	for _, e := range c.entries {
		if e.endpoint != endpoint || e.modelID != id || e.discoveryOnly {
			continue
		}
		if e.file.ContextLimit == 0 && e.settings.ContextLimit == 0 {
			return false
		}
		declared = true
	}
	return declared
}

// ollamaName returns one spelling for the names Ollama reads as one model: the
// default registry and namespace are optional, an untagged name means its latest
// tag, and case does not matter.
func ollamaName(name string) string {
	name = strings.TrimPrefix(strings.ToLower(name), "registry.ollama.ai/")
	name = strings.TrimPrefix(name, "library/")
	if !strings.Contains(name[strings.LastIndex(name, "/")+1:], ":") {
		name += ":latest"
	}
	return name
}

// applyLoadedWindows replaces a model's window with the one Ollama loaded it
// with.
//
// Ollama sizes an unconfigured window from the machine's memory and cuts a
// longer prompt without telling the client, so the advertised window can be
// far too large. Only a loaded model reports the real one, and a probe does
// not load models. A server that does not list its loaded models keeps what
// the show reported.
func (c *Catalog) applyLoadedWindows(ctx context.Context, client *http.Client, endpoint Endpoint, key string, models map[string]Discovered, local []string) {
	body, err := c.get(ctx, client, serverRoot(endpoint.Endpoint)+"/api/ps", endpoint, key)
	if err != nil {
		return
	}
	var ps struct {
		Models []struct {
			Name          string `json:"name"`
			ContextLength int    `json:"context_length"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &ps); err != nil {
		return
	}
	loaded := map[string]int{}
	for _, m := range ps.Models {
		if m.ContextLength > 0 {
			loaded[ollamaName(m.Name)] = m.ContextLength
		}
	}
	for id, model := range models {
		if length := loaded[ollamaName(id)]; length > 0 {
			model.ContextLimit = length
			models[id] = model
		}
	}
	unknown := slices.DeleteFunc(local, func(id string) bool {
		return loaded[ollamaName(id)] > 0 || c.windowConfigured(endpoint.Name, id)
	})
	if len(unknown) > 0 {
		slices.Sort(unknown)
		c.warn("ollama reports no loaded window for these models, so the advertised maximum is used; "+
			"set context_limit, or OLLAMA_CONTEXT_LENGTH on the server",
			slog.Any("models", unknown))
	}
}

// showWorkers is how many model shows one probe has in flight at once.
const showWorkers = 6

// showLimit is how many models one probe asks about.
//
// A model show is one request per model, and the probe shares one budget, so the
// probe asks about as many as that budget serves. A longer list keeps the fields
// the list itself reported; the ids past this are the ones that arrive without a
// per-model report, which is the answer a local server's hundredth model has
// always had.
const showLimit = 64

// contextLength returns the context window a model reports.
//
// Ollama names it in the model info, under the architecture's key:
// {"gemma3.context_length":131072}.
func contextLength(info map[string]any) int {
	longest := 0
	for key, value := range info {
		if !strings.HasSuffix(key, ".context_length") && key != "context_length" {
			continue
		}
		length, ok := value.(float64)
		if !ok {
			continue
		}
		if int(length) > longest {
			longest = int(length)
		}
	}
	return longest
}

// templateReasoning returns the reasoning control a chat template
// carries.
//
// A template that mentions enable_thinking is switched by the request's
// chat template arguments.
func templateReasoning(template string) *core.ReasoningControl {
	if !strings.Contains(template, "enable_thinking") {
		return nil
	}
	return &core.ReasoningControl{
		Mode:  core.ReasoningToggle,
		Param: core.ReasoningPathToggle,
	}
}

// hasCapability reports whether a list of capabilities holds one.
func hasCapability(capabilities []string, name string) bool {
	for _, capability := range capabilities {
		if capability == name {
			return true
		}
	}
	return false
}

// discoveredLayer turns a discovered model into the fields of the
// discovery layer.
func discoveredLayer(model Discovered, endpointURL string) core.ModelInfo {
	info := core.ModelInfo{
		Endpoint:        endpointURL,
		ModelID:         model.ModelID,
		API:             model.API,
		ContextLimit:    model.ContextLimit,
		InputLimit:      model.InputLimit,
		MaxOutput:       model.MaxOutput,
		PrefixCache:     model.PrefixCache,
		Tools:           core.ToolCalling{Mode: model.Tools},
		Inputs:          model.Inputs,
		ReasoningLevels: model.ReasoningLevels,
	}
	if model.Reasoning != nil {
		info.Reasoning = *model.Reasoning
	}
	return info
}

// get reads a URL with the endpoint's credential.
func (c *Catalog) get(ctx context.Context, client *http.Client, url string, endpoint Endpoint, key string) ([]byte, error) {
	return c.request(ctx, client, http.MethodGet, url, nil, endpoint, key)
}

// post sends a JSON body to a URL with the endpoint's credential.
func (c *Catalog) post(ctx context.Context, client *http.Client, url string, payload any, endpoint Endpoint, key string) ([]byte, error) {
	return c.request(ctx, client, http.MethodPost, url, payload, endpoint, key)
}

// request sends one probe request, and asks again without the credential when the
// endpoint refuses the key it was given.
//
// The endpoint's key is what a hosted provider's list is served to, so the probe
// carries it. An endpoint that reads no key — a local server, a gateway whose list
// is public — refuses the header instead of ignoring it, and a stored key that one
// endpoint takes must not turn another endpoint's answer into a refusal: the
// second ask is the anonymous one every probe used to make.
func (c *Catalog) request(ctx context.Context, client *http.Client, method, url string, payload any, endpoint Endpoint, key string) ([]byte, error) {
	body, sent, refused, err := c.send(ctx, client, method, url, payload, endpoint, key)
	if err != nil && refused && sent != "" {
		body, _, _, err = c.send(ctx, client, method, url, payload, endpoint, "")
	}
	return body, err
}

// endpointKey returns the key the endpoint's credential resolves to, or the empty
// string when none is in reach.
//
// It is asked once per probe, not per request: the fan-out runs the requests in
// parallel, and the answer is the probe's, not each request's.
func (c *Catalog) endpointKey(endpoint Endpoint) string {
	if c.opts.EndpointKey == nil {
		return ""
	}
	return c.opts.EndpointKey(endpoint.Name, endpoint.Credential)
}

// send sends one request and reads the answer.
//
// The key, when there is one, rides in the header the OpenAI-compatible shape reads
// it from. The refusal flag says the endpoint answered 401 or 403, which is the one
// answer a caller can settle by asking differently.
func (c *Catalog) send(ctx context.Context, client *http.Client, method, url string, payload any, endpoint Endpoint, key string) ([]byte, string, bool, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, key, false, fmt.Errorf("catalog: the request for %s is not buildable: %w", url, err)
		}
		body = strings.NewReader(string(encoded))
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, key, false, fmt.Errorf("catalog: the request for %s is not buildable: %w", url, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.opts.UserAgent != "" {
		req.Header.Set("User-Agent", c.opts.UserAgent)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, key, false, fmt.Errorf("catalog: the request for %s failed: %w", req.URL.Redacted(), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		refused := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden
		return nil, key, refused, &statusError{url: req.URL.Redacted(), status: resp.StatusCode}
	}
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, key, false, fmt.Errorf("catalog: the answer from %s is not readable: %w", req.URL.Redacted(), err)
	}
	return answer, key, false, nil
}

// withTimeout bounds one probe.
func (c *Catalog) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.probeTimeout())
}

// probeTimeout returns the bound one probe gets.
func (c *Catalog) probeTimeout() time.Duration {
	if c.opts.ProbeTimeout > 0 {
		return c.opts.ProbeTimeout
	}
	return DefaultProbeTimeout
}

// statusError is a probe that the endpoint refused.
type statusError struct {
	url    string
	status int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("catalog: %s answered with status %d", e.url, e.status)
}

// isNotFound reports whether a failure is the endpoint saying that the
// shape is not there.
func isNotFound(err error) bool {
	var status *statusError
	if !errors.As(err, &status) {
		return false
	}
	return status.status == http.StatusNotFound || status.status == http.StatusMethodNotAllowed
}

// openAIBase returns the OpenAI-compatible base of an endpoint.
//
// The split is poo's own: a base whose path ends in a versioned segment
// keeps it — the version is the endpoint's own word, and appending
// another would name a path the endpoint does not serve — and a base
// that names no version gets /v1 beside it.
func openAIBase(baseURL string) string {
	root, version := core.SplitEndpointBase(baseURL)
	return root + version
}

// serverRoot returns the root of an endpoint, without its OpenAI-
// compatible path.
//
// The split is poo's own: the shape probes ask the root a base's own
// version hangs from, so a versioned base loses the segment and a bare
// base keeps itself.
func serverRoot(baseURL string) string {
	root, _ := core.SplitEndpointBase(baseURL)
	return root
}

// sortedKeys returns the sorted keys of a map.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// sortedModelIDs returns the sorted ids of the discovered models.
func sortedModelIDs(m map[string]Discovered) []string {
	return sortedKeys(m)
}
