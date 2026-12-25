package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/auth"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/provider/claudeagent"
)

// The welcome flow is what `poo init` asks, and what a bare `poo` runs when
// discovery finds no settings file: where models come from, which one
// chats, which interface opens, and how careful the session is.

const (
	defaultLocalURL     = "http://localhost:11434/v1"
	defaultContextLimit = 131072
)

// The seams the flow reaches the machine through.
var (
	lookPath = exec.LookPath
	hostOS   = runtime.GOOS
	// localClient probes a local endpoint for the models it serves.
	localClient = &http.Client{Timeout: 3 * time.Second}
)

// wizard asks the questions. Every answer is read from in, so the whole
// flow works with one scan of the input.
type wizard struct {
	ctx            context.Context
	in             *bufio.Scanner
	stdout, stderr io.Writer
	settings       *config.Settings
	opts           initOptions
}

// runWelcome walks an operator through their first run. It works from the
// settings the front door resolved and reloads only after a sign-in. It
// returns the written settings path and whether to open the UI.
func runWelcome(settings *config.Settings, stdout, stderr io.Writer) (string, bool) {
	w := newWizard(settings, initOptions{}, stdout, stderr)
	fmt.Fprintf(stderr, "Welcome to poo.\n\nFour questions set up a model, an interface and a safety posture. The answers go into files you can edit later.\n\n")
	path, err := w.run()
	if err != nil {
		fmt.Fprintf(stderr, "poo: %v\n", err)
		return "", false
	}
	return path, true
}

func newWizard(settings *config.Settings, opts initOptions, stdout, stderr io.Writer) *wizard {
	return &wizard{
		ctx:      context.Background(),
		in:       bufio.NewScanner(os.Stdin),
		stdout:   stdout,
		stderr:   stderr,
		settings: settings,
		opts:     opts,
	}
}

// run collects the answers and writes, or prints, the files. It returns the
// settings file's path, empty for a dry run.
func (w *wizard) run() (string, error) {
	dir, err := config.UserConfigDir()
	if err != nil {
		return "", err
	}
	// A collision is refused before the first question, not after the last.
	if !w.opts.force && !w.opts.dryRun {
		found, err := starterCollisions(dir)
		if err != nil {
			return "", err
		}
		if len(found) > 0 {
			return "", collisionError(found)
		}
	}
	answers, err := w.answers()
	if err != nil {
		return "", err
	}
	return w.finish(dir, answers)
}

func (w *wizard) answers() (starter, error) {
	var s starter
	var err error
	if w.opts.model != "" {
		err = w.namedModel(&s)
	} else {
		err = w.modelSource(&s)
	}
	if err != nil {
		return s, err
	}
	if err := w.deciderModel(&s); err != nil {
		return s, err
	}
	if s.ui = w.opts.ui; s.ui == "" {
		doors := frontDoorNames()
		switch len(doors) {
		case 0:
		case 1:
			s.ui = doors[0]
		default:
			labels := make([]string, len(doors))
			for i, name := range doors {
				switch name {
				case "tui":
					labels[i] = "tui   fullscreen terminal UI"
				case "repl":
					labels[i] = "repl  line-oriented readline REPL"
				default:
					labels[i] = fmt.Sprintf("%-5s %s", name, frontDoors[name](io.Discard).Short)
				}
			}
			if s.ui, err = w.choose("Interface:", labels, doors); err != nil {
				return s, err
			}
		}
	}
	if s.posture = w.opts.posture; s.posture == "" {
		if s.posture, err = w.choose("Safety posture:", []string{
			"balanced  run normal edits and commands, ask before rm -rf and git push --force",
			"careful   ask before every side-effecting call, protect key and .env files",
			"yolo      allow everything (containers, VMs, full-trust work)",
		}, []string{postureBalanced, postureCareful, postureYolo}); err != nil {
			return s, err
		}
	}
	if s.posture == postureCareful && hostOS == "linux" {
		if _, err := lookPath("bwrap"); err == nil {
			s.bwrap, err = w.yesByDefault("Run bash commands in a bwrap sandbox? [Y/n] ")
			if err != nil {
				return s, err
			}
		}
	}
	return s, nil
}

// line reads one answer. Under --yes every answer is the empty one, which
// takes the default.
func (w *wizard) line() (string, error) {
	if w.opts.yes {
		return "", nil
	}
	if !w.in.Scan() {
		return "", fmt.Errorf("the input ended: nothing was set up")
	}
	return strings.TrimSpace(w.in.Text()), nil
}

// pick asks for a number from 1 to n; an empty answer picks the first.
func (w *wizard) pick(prompt string, n int, what string) (int, error) {
	fmt.Fprint(w.stderr, prompt)
	line, err := w.line()
	if err != nil {
		return 0, fmt.Errorf("no %s was chosen: %w", what, err)
	}
	if line == "" {
		return 0, nil
	}
	choice, err := strconv.Atoi(line)
	if err != nil || choice < 1 || choice > n {
		return 0, fmt.Errorf("no %s was chosen: %q is not one of the choices", what, line)
	}
	return choice - 1, nil
}

// choose lists labels and returns the value beside the picked one.
func (w *wizard) choose(title string, labels, values []string) (string, error) {
	// A question --yes answers is not worth printing.
	if w.opts.yes {
		return values[0], nil
	}
	fmt.Fprintln(w.stderr, title)
	for i, label := range labels {
		fmt.Fprintf(w.stderr, "  %d. %s\n", i+1, label)
	}
	i, err := w.pick(fmt.Sprintf("Which one? [1-%d, empty for 1] ", len(labels)), len(labels), strings.ToLower(strings.TrimSuffix(title, ":")))
	if err != nil {
		return "", err
	}
	return values[i], nil
}

func (w *wizard) yesByDefault(prompt string) (bool, error) {
	if w.opts.yes {
		return true, nil
	}
	fmt.Fprint(w.stderr, prompt)
	line, err := w.line()
	if err != nil {
		return false, err
	}
	switch strings.ToLower(line) {
	case "", "y", "yes":
		return true, nil
	case "n", "no":
		return false, nil
	}
	return false, fmt.Errorf("%q is neither yes nor no: nothing was set up", line)
}

// namedModel takes --model in place of the first two questions.
func (w *wizard) namedModel(s *starter) error {
	if id, ok := strings.CutPrefix(w.opts.model, claudeagent.Provider+"/"); ok && id != "" {
		s.claude, s.model = id, w.opts.model
		return nil
	}
	info, err := w.catalog().Resolve(w.opts.model)
	if err != nil {
		return fmt.Errorf("--model: %w (sign in with `poo login` first, or run `poo models`)", err)
	}
	if !info.HasOp(core.OpChat) {
		return fmt.Errorf("--model: %q does not serve chat", w.opts.model)
	}
	s.model = info.Name
	return nil
}

func (w *wizard) modelSource(s *starter) error {
	claudeLabel := "claude-agent  the Claude Code CLI and its own login"
	if _, err := lookPath("claude"); err != nil {
		claudeLabel += " (claude was not found on PATH)"
	}
	source, err := w.choose("Model source:", []string{
		"Built-in provider  sign in to a hosted service",
		"Local endpoint     an OpenAI-compatible server",
		claudeLabel,
	}, []string{"builtin", "local", "claude"})
	if err != nil {
		return err
	}
	switch source {
	case "local":
		return w.localModel(s)
	case "claude":
		s.claude, err = w.choose("Claude model:", []string{"claude-agent/sonnet", "claude-agent/opus"}, []string{"sonnet", "opus"})
		s.model = claudeagent.Provider + "/" + s.claude
		return err
	}
	return w.builtinModel(s)
}

// builtinModel signs in when there is no credential, then picks the chat
// model. If a provider serves no chat turns, the operator can sign in again.
func (w *wizard) builtinModel(s *starter) error {
	again := false
	for {
		if err := w.signIn(again); err != nil {
			return err
		}
		var models []string
		for _, info := range w.catalog().List() {
			if info.HasOp(core.OpChat) {
				models = append(models, info.Name)
			}
		}
		if len(models) > 0 {
			if !w.opts.yes {
				fmt.Fprintln(w.stderr, "The models that can run chat:")
				for i, name := range models {
					fmt.Fprintf(w.stderr, "  %d. %s\n", i+1, name)
				}
			}
			i := 0
			if !w.opts.yes {
				var err error
				if i, err = w.pick(fmt.Sprintf("Chat model? [1-%d, empty for %s] ", len(models), models[0]), len(models), "model"); err != nil {
					return err
				}
			}
			s.model = models[i]
			return nil
		}
		refusal := "no model in the catalog serves chat"
		if w.opts.yes || w.opts.dryRun {
			return fmt.Errorf("%s: run `poo login` first, or name one with --model", refusal)
		}
		fmt.Fprintf(w.stderr, "poo: %s. The credential signs in to a provider whose models are not chat models, and no key in the environment wakes one.\n", refusal)
		fmt.Fprint(w.stderr, "Sign in with another provider? [y/N] ")
		if !confirmed(w.in) {
			return fmt.Errorf("nothing was set up. Run `poo init` again, or name the chat model in a settings file")
		}
		again = true
	}
}

// signIn makes sure a credential is in poo's own file. The one that is there
// counts. Again is a re-sign-in, which replaces it. A dry run and --yes
// never sign in: they work from what is already there.
func (w *wizard) signIn(again bool) error {
	// The credential file resolves the way the picker's catalog does, so a
	// sign-in writes where the picker reads.
	credPath, err := pooCredentialFile("", w.settings)
	if err != nil {
		return err
	}
	if w.opts.yes || w.opts.dryRun {
		return nil
	}
	if !again {
		if _, err := os.Stat(credPath); err == nil {
			fmt.Fprintf(w.stderr, "A credential is already in %s.\n", credPath)
			return nil
		}
	}
	o := loginOptions{force: again, command: "poo"}
	flow, ok := o.choose(w.in, w.stderr)
	if !ok {
		return fmt.Errorf("nothing was set up")
	}
	if _, failed := o.signInAndStore(w.ctx, flow, "", w.settings, w.in, w.stdout, w.stderr); failed {
		return fmt.Errorf("nothing was set up")
	}
	// The credential file the defaults read changed with the sign-in.
	resolved, err := config.LoadDefaults()
	if err != nil {
		return err
	}
	w.settings = resolved
	return nil
}

func (w *wizard) catalog() *catalog.Catalog {
	options := w.settings.CatalogOptions()
	options.UserAgent = userAgent()
	return catalog.New(options)
}

// deciderModel offers the decision-capable models, when the catalog has any.
// An empty answer skips it.
func (w *wizard) deciderModel(s *starter) error {
	if w.opts.yes {
		return nil
	}
	var models []string
	for _, info := range w.catalog().List() {
		// The Codex provider answers no decision questions.
		if info.Provider != auth.ProviderCodex && (info.HasOp(core.OpDecisions) || info.HasOp(core.OpSystemOne)) {
			models = append(models, info.Name)
		}
	}
	if len(models) == 0 {
		return nil
	}
	fmt.Fprintln(w.stderr, "A decider model can answer permission asks for you. These can:")
	for i, name := range models {
		fmt.Fprintf(w.stderr, "  %d. %s\n", i+1, name)
	}
	fmt.Fprintf(w.stderr, "Decider model? [1-%d, empty to skip] ", len(models))
	line, err := w.line()
	if err != nil || line == "" {
		return err
	}
	choice, err := strconv.Atoi(line)
	if err != nil || choice < 1 || choice > len(models) {
		return fmt.Errorf("no decider was chosen: %q is not one of the choices", line)
	}
	s.decider = models[choice-1]
	return nil
}

// localModel asks where the server is and which of its models chats.
func (w *wizard) localModel(s *starter) error {
	local := &starterLocal{baseURL: defaultLocalURL, contextLimit: defaultContextLimit}
	fmt.Fprintf(w.stderr, "Base URL? [empty for %s] ", defaultLocalURL)
	line, err := w.line()
	if err != nil {
		return err
	}
	if line != "" {
		local.baseURL = strings.TrimRight(line, "/")
	}
	if u, err := url.Parse(local.baseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%q is not an http or https URL", local.baseURL)
	}
	fmt.Fprint(w.stderr, "Environment variable holding the API key? [empty for none] ")
	if local.apiKeyEnv, err = w.line(); err != nil {
		return err
	}
	// The answer is written to the settings, so a pasted key is refused and
	// never echoed.
	if !envName(local.apiKeyEnv) {
		return fmt.Errorf("that is not an environment variable name: give the name, not the key")
	}

	models, err := w.probeLocal(local.baseURL, local.apiKeyEnv)
	if err != nil {
		fmt.Fprintf(w.stderr, "Could not list the server's models: %v\n", err)
	}
	if len(models) > 0 {
		fmt.Fprintln(w.stderr, "The server's models:")
		for i, model := range models {
			fmt.Fprintf(w.stderr, "  %d. %s\n", i+1, model.id)
		}
		i, err := w.pick(fmt.Sprintf("Chat model? [1-%d, empty for %s] ", len(models), models[0].id), len(models), "model")
		if err != nil {
			return err
		}
		local.modelID = models[i].id
		if models[i].contextLimit > 0 {
			local.contextLimit = models[i].contextLimit
		}
	} else {
		fmt.Fprint(w.stderr, "Model ID? ")
		if local.modelID, err = w.line(); err != nil {
			return err
		}
		if local.modelID == "" {
			return fmt.Errorf("no model was chosen")
		}
	}

	fmt.Fprintf(w.stderr, "Context limit in tokens? [empty for %d] ", local.contextLimit)
	if line, err = w.line(); err != nil {
		return err
	}
	if line != "" {
		if local.contextLimit, err = strconv.Atoi(line); err != nil || local.contextLimit <= 0 {
			return fmt.Errorf("%q is not a context limit", line)
		}
	}
	s.local, s.model = local, "local/"+local.modelID
	return nil
}

func envName(name string) bool {
	for i, r := range name {
		if r != '_' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return true
}

type localProbedModel struct {
	id           string
	contextLimit int
}

// probeErrorHandler captures the first error attribute logged by a catalog
// probe so the wizard can report why a local endpoint could not be listed.
type probeErrorHandler struct {
	onErr func(error)
}

func (*probeErrorHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *probeErrorHandler) Handle(_ context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if err, ok := a.Value.Any().(error); ok && err != nil {
			h.onErr(err)
			return false
		}
		return true
	})
	return nil
}

func (h *probeErrorHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *probeErrorHandler) WithGroup(string) slog.Handler      { return h }

// probeLocal asks the catalog's endpoint probe what models a local server
// serves, reusing its OpenAI, llama.cpp, and Ollama discovery logic.
func (w *wizard) probeLocal(baseURL, apiKeyEnv string) ([]localProbedModel, error) {
	options := w.settings.CatalogOptions()
	options.Settings.Endpoints["local"] = catalog.EndpointSettings{
		Endpoint:  baseURL,
		APIKeyEnv: apiKeyEnv,
	}
	options.UserAgent = userAgent()
	options.HTTPClient = localClient
	options.Cached = false
	tmp, err := os.MkdirTemp("", "poo-init-probe-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	options.StateDir = tmp
	var probeErr error
	options.Logger = slog.New(&probeErrorHandler{onErr: func(err error) {
		if probeErr == nil {
			probeErr = err
		}
	}})
	cat := catalog.New(options)
	_ = cat.ReprobeEndpoint(w.ctx, "local")
	var models []localProbedModel
	for _, info := range cat.List() {
		if info.Provider != "local" || info.ModelID == "" {
			continue
		}
		// The ids are a server's words: one that could redraw the terminal
		// is not offered.
		if strings.ContainsFunc(info.ModelID, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			continue
		}
		var discoveredLimit int
		if info.Source["context_limit"] == catalog.LayerDiscovery {
			discoveredLimit = info.ContextLimit
		}
		models = append(models, localProbedModel{
			id:           info.ModelID,
			contextLimit: discoveredLimit,
		})
	}
	return models, probeErr
}

// finish writes the files, or prints them for a dry run.
func (w *wizard) finish(dir string, answers starter) (string, error) {
	files := answers.files()
	if w.opts.dryRun {
		for _, file := range files {
			fmt.Fprintf(w.stdout, "--- %s ---\n%s", filepath.Join(dir, file.name), file.body)
		}
		return "", nil
	}
	written, backup, err := writeStarter(dir, files, w.opts.force)
	if err != nil {
		return "", fmt.Errorf("writing the settings: %w", err)
	}
	path := written[len(written)-1]
	fmt.Fprintln(w.stdout, "\nWrote:")
	for _, file := range written {
		fmt.Fprintf(w.stdout, "  %s\n", file)
	}
	if backup != "" {
		fmt.Fprintf(w.stdout, "The old %s was moved to %s, so it does not shadow settings.yaml.\n", config.SettingsFileName, backup)
	}
	reportChatRole(w.stdout, path)
	fmt.Fprint(w.stdout, `
Next steps:
  - Verify models and credentials: poo roles
  - Customize with your agent: ask poo to "run `+"`poo docs`"+` and customize my settings"
    (for example, add a reviewer profile, tune permissions, or add a local model).
`)
	return path, nil
}

// reportChatRole says whether the written chat role resolves, reading only
// what is on disk.
func reportChatRole(stdout io.Writer, path string) {
	settings, err := config.LoadStrict(path)
	if err != nil {
		fmt.Fprintf(stdout, "Warning: roles.chat does not resolve yet: %v\n", err)
		return
	}
	resolution, err := settings.ResolveLaunchRoles(config.Overrides{}, "code")
	if err != nil {
		fmt.Fprintf(stdout, "Warning: roles.chat does not resolve yet: %v\n", err)
		return
	}
	resolved, err := resolveStarterRole(path, "code", catalog.RoleChat)
	if err != nil {
		chat := resolution.Roles[catalog.RoleChat]
		if provider, _, ok := strings.Cut(chat, "/"); ok && settings.Endpoints[provider].Command != "" {
			fmt.Fprintf(stdout, "roles.chat is set to %s (models are probed from %q on first run or `poo models`).\n", chat, settings.Endpoints[provider].Command)
			return
		}
		fmt.Fprintf(stdout, "Warning: roles.chat does not resolve yet: %v\n", err)
		return
	}
	fmt.Fprintf(stdout, "roles.chat resolves to %s (%s).\n", resolved.Name, resolved.Provider)
}

// resolveStarterRole resolves one role of the settings at path the way
// `poo roles` does.
func resolveStarterRole(path, profileName string, role catalog.Role) (core.ModelInfo, error) {
	settings, err := config.LoadStrict(path)
	if err != nil {
		return core.ModelInfo{}, err
	}
	resolution, err := settings.ResolveLaunchRoles(config.Overrides{}, profileName)
	if err != nil {
		return core.ModelInfo{}, err
	}
	options := resolution.Apply(settings).CatalogOptions()
	options.UserAgent = userAgent()
	return catalog.New(options).Role(role)
}
