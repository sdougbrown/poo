package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/pelletier/go-toml/v2"
	clicontract "github.com/sdougbrown/cli-contract"
	"gopkg.in/yaml.v3"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/safety/protect"
	"github.com/sdougbrown/poo/workspace/host"
	"github.com/sdougbrown/poo/workspace/protocol"
)

// The workspace host policy file's complete schema: protected path globs
// and per-tool working-directory restriction booleans.
const (
	hostPolicyProtectedPathsKey = "protected_paths"
	hostPolicyRestrictKey       = "restrict"
)

// workspaceHostLong is the help body of `poo workspace host`.
const workspaceHostLong = `Serve one remote workspace over the workspace protocol.

The host serves its workspace root and the linked tools with the immutable
policy loaded from --settings before it listens. The policy file is a
dedicated host-policy file, not a session settings file:

  protected_paths:
    - "~/.ssh/**"
    - "**/.env"
  restrict:
    read: true
    grep: true
    edit: true
    write: false
    patch: true

protected_paths is an array of protected-path globs. restrict maps only the
boolean keys read, grep, edit, write and patch; true confines that tool to
the host's effective root. At least one protection is required. The policy
file is JSON, TOML or YAML (.json, .toml, .yaml or .yml), is read once at
startup, and rejects every unknown key and wrong type. It is never merged
with settings, profiles or the environment.

--listen names a unix:///absolute/path or tcp://host:port address.
--credential-env names the environment variable holding the bearer
credential, never its value; the variable must be set and non-empty. --root
names the workspace root and defaults to the current directory. No flag
takes a credential value.

A host that cannot provide contained process-tree teardown refuses to start.
On Linux that means the bubblewrap executor; native macOS and Windows
containment is deferred. SIGINT and SIGTERM close the host, cancel active
calls and remove the Unix socket the host created.`

// workspaceCommand declares `poo workspace`.
func workspaceCommand(stdout io.Writer) *clicontract.Command {
	return &clicontract.Command{
		Name:  "workspace",
		Short: "Serve a remote workspace host",
		Long: `Remote workspaces run a session's workspace-dependent tools on a host beside the files.

  poo workspace host --listen ADDRESS --credential-env ENV [--root DIR] --settings FILE

A session binds a remote workspace in its settings; poo workspace host serves one.`,
		Subcommands: []*clicontract.Command{workspaceHostCommand(stdout)},
	}
}

// workspaceHostCommand declares `poo workspace host`.
func workspaceHostCommand(stdout io.Writer) *clicontract.Command {
	return &clicontract.Command{
		Name:  "host",
		Short: "Serve a remote workspace host",
		Long:  workspaceHostLong,
		Flags: []clicontract.Flag{
			{Name: "listen", Kind: clicontract.String, Required: true, Usage: "Listen address: unix:///absolute/path or tcp://host:port"},
			{Name: "credential-env", Kind: clicontract.String, Required: true, Usage: "Name of the environment variable holding the bearer credential (never its value)"},
			{Name: "root", Kind: clicontract.String, Usage: "Host workspace root directory (default: the current directory)"},
		},
		Handle: func(ctx context.Context, inv clicontract.Invocation, stderr io.Writer) (any, error) {
			return handleWorkspaceHost(ctx, inv, stdout, stderr), nil
		},
	}
}

// workspaceHostPolicy is the immutable policy snapshot `poo workspace host`
// loads from its dedicated host-policy file before it listens.
type workspaceHostPolicy struct {
	ProtectedPaths []string
	RestrictRead   bool
	RestrictGrep   bool
	RestrictEdit   bool
	RestrictWrite  bool
	RestrictPatch  bool
}

// hasProtection reports whether the policy configures at least one
// protection: a non-empty protected-path glob or any true restrict entry.
func (p workspaceHostPolicy) hasProtection() bool {
	for _, glob := range p.ProtectedPaths {
		if strings.TrimSpace(glob) != "" {
			return true
		}
	}
	return p.RestrictRead || p.RestrictGrep || p.RestrictEdit || p.RestrictWrite || p.RestrictPatch
}

// workspaceHostOptions is the validated input to a running host.
type workspaceHostOptions struct {
	listen        string
	credentialEnv string
	root          string
	policy        workspaceHostPolicy
}

// handleWorkspaceHost runs `poo workspace host` until a signal stops it.
func handleWorkspaceHost(ctx context.Context, inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	opts, err := workspaceHostOptionsFrom(inv)
	if err != nil {
		fmt.Fprintf(stderr, "poo workspace host: %v\n", err)
		return exit{usageExitCode}
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restore default handling once shutdown begins so a second signal
	// terminates immediately instead of waiting on teardown.
	restore := context.AfterFunc(ctx, stop)
	defer restore()
	if err := runWorkspaceHost(ctx, opts, stdout); err != nil {
		fmt.Fprintf(stderr, "poo workspace host: %v\n", err)
		return exit{operationalExitCode}
	}
	return exit{}
}

// workspaceHostOptionsFrom reads the command's flags, loads the immutable
// host policy and validates every startup input that can be refused before
// a host is constructed.
func workspaceHostOptionsFrom(inv clicontract.Invocation) (workspaceHostOptions, error) {
	for _, spec := range sharedFlagSpecs() {
		if spec.Name == "settings" {
			continue
		}
		if inv.Supplied[spec.Name] {
			return workspaceHostOptions{}, fmt.Errorf("--%s does not configure a workspace host: --settings is the only policy source", spec.Name)
		}
	}
	listen := inv.Flags["listen"]
	if _, err := protocol.ParseAddress(listen); err != nil {
		return workspaceHostOptions{}, fmt.Errorf("--listen: %w", err)
	}
	credentialEnv := inv.Flags["credential-env"]
	if !validWorkspaceHostCredentialEnv(credentialEnv) {
		return workspaceHostOptions{}, errors.New("--credential-env must be an environment variable name (letters, digits and underscores, not starting with a digit); it never takes the credential value")
	}
	settingsPath := inv.Flags["settings"]
	if settingsPath == "" {
		return workspaceHostOptions{}, errors.New("--settings is required: it names the host-policy file")
	}
	policyPath, err := config.ResolveSettingPath("", settingsPath)
	if err != nil {
		return workspaceHostOptions{}, fmt.Errorf("--settings %s: %w", settingsPath, err)
	}
	policy, err := loadWorkspaceHostPolicy(policyPath)
	if err != nil {
		return workspaceHostOptions{}, err
	}
	if credential, ok := os.LookupEnv(credentialEnv); !ok || credential == "" {
		return workspaceHostOptions{}, fmt.Errorf("credential environment variable %q is unset or empty", credentialEnv)
	}
	root := inv.Flags["root"]
	if inv.Supplied["root"] && strings.TrimSpace(root) == "" {
		return workspaceHostOptions{}, errors.New("--root must name a directory")
	}
	resolvedRoot, err := resolveWorkspaceHostRoot(root)
	if err != nil {
		return workspaceHostOptions{}, err
	}
	return workspaceHostOptions{
		listen:        listen,
		credentialEnv: credentialEnv,
		root:          resolvedRoot,
		policy:        policy,
	}, nil
}

// validWorkspaceHostCredentialEnv reports whether name is an environment
// variable name: letters, digits and underscores, not starting with a digit.
// No value is ever accepted as a name.
func validWorkspaceHostCredentialEnv(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r == '_':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// resolveWorkspaceHostRoot resolves the workspace root to the canonical
// absolute directory the host serves. An empty root means the current
// working directory.
func resolveWorkspaceHostRoot(root string) (string, error) {
	if root == "" {
		working, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolving the current directory: %w", err)
		}
		root = working
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("--root %q: %w", root, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("--root %q: %w", root, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("--root %q: %w", root, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("--root %q is not a directory", root)
	}
	return resolved, nil
}

// runWorkspaceHost binds the listener, prints one startup line naming only
// the listen address and root, and serves until ctx is cancelled. A failure
// after the listener exists closes the host and removes only its own socket.
func runWorkspaceHost(ctx context.Context, opts workspaceHostOptions, stdout io.Writer) error {
	h, err := host.New(host.Config{
		Listen:         opts.listen,
		Root:           opts.root,
		CredentialEnv:  opts.credentialEnv,
		ProtectedPaths: append([]string(nil), opts.policy.ProtectedPaths...),
		RestrictRead:   opts.policy.RestrictRead,
		RestrictGrep:   opts.policy.RestrictGrep,
		RestrictEdit:   opts.policy.RestrictEdit,
		RestrictWrite:  opts.policy.RestrictWrite,
		RestrictPatch:  opts.policy.RestrictPatch,
	})
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "listening on %s (root %s)\n", h.Addr(), opts.root); err != nil {
		return errors.Join(fmt.Errorf("writing startup line: %w", err), closeWorkspaceHost(h))
	}
	serveErr := h.Serve(ctx)
	return errors.Join(serveErr, closeWorkspaceHost(h))
}

func closeWorkspaceHost(h *host.Host) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return h.Close(ctx)
}

// loadWorkspaceHostPolicy reads and validates one host-policy file. The
// file is read once and its fields are copied into the returned snapshot;
// no settings load, profile, discovery or model/session runtime runs.
func loadWorkspaceHostPolicy(path string) (workspaceHostPolicy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return workspaceHostPolicy{}, fmt.Errorf("reading host policy %s: %w", path, err)
	}
	doc, err := decodeWorkspaceHostPolicy(path, data)
	if err != nil {
		return workspaceHostPolicy{}, fmt.Errorf("host policy %s: %w", path, err)
	}
	policy, err := workspaceHostPolicyFrom(doc)
	if err != nil {
		return workspaceHostPolicy{}, fmt.Errorf("host policy %s: %w", path, err)
	}
	if err := validateWorkspaceHostPolicy(policy); err != nil {
		return workspaceHostPolicy{}, fmt.Errorf("host policy %s: %w", path, err)
	}
	return policy, nil
}

// decodeWorkspaceHostPolicy decodes the policy document by file extension.
func decodeWorkspaceHostPolicy(path string, data []byte) (map[string]any, error) {
	var doc map[string]any
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("not valid JSON: %w", err)
		}
	case ".yaml", ".yml":
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("not valid YAML: %w", err)
		}
	case ".toml":
		if err := toml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("not valid TOML: %w", err)
		}
	default:
		return nil, errors.New("file extension must be .yaml, .yml, .json or .toml")
	}
	if doc == nil {
		return nil, errors.New("the policy must be a mapping")
	}
	return doc, nil
}

// workspaceHostPolicyFrom enforces the policy file's complete key set and
// value types, naming the field path on every failure.
func workspaceHostPolicyFrom(doc map[string]any) (workspaceHostPolicy, error) {
	var policy workspaceHostPolicy
	var unknown []string
	for key := range doc {
		if key != hostPolicyProtectedPathsKey && key != hostPolicyRestrictKey {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return workspaceHostPolicy{}, fmt.Errorf("unknown key %q; only protected_paths and restrict are allowed", unknown[0])
	}
	if raw, ok := doc[hostPolicyProtectedPathsKey]; ok {
		list, ok := raw.([]any)
		if !ok {
			return workspaceHostPolicy{}, errors.New("protected_paths must be an array of strings")
		}
		globs := make([]string, 0, len(list))
		for i, item := range list {
			glob, ok := item.(string)
			if !ok {
				return workspaceHostPolicy{}, fmt.Errorf("protected_paths[%d] must be a string", i)
			}
			globs = append(globs, glob)
		}
		policy.ProtectedPaths = globs
	}
	if raw, ok := doc[hostPolicyRestrictKey]; ok {
		restrict, ok := policyMap(raw)
		if !ok {
			return workspaceHostPolicy{}, errors.New("restrict must be an object with read, grep, edit, write and patch keys")
		}
		keys := make([]string, 0, len(restrict))
		for key := range restrict {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			switch key {
			case "read", "grep", "edit", "write", "patch":
			default:
				return workspaceHostPolicy{}, fmt.Errorf("restrict.%s is not a supported key; allowed keys are read, grep, edit, write and patch", key)
			}
		}
		for _, key := range keys {
			value, ok := restrict[key].(bool)
			if !ok {
				return workspaceHostPolicy{}, fmt.Errorf("restrict.%s must be a boolean", key)
			}
			switch key {
			case "read":
				policy.RestrictRead = value
			case "grep":
				policy.RestrictGrep = value
			case "edit":
				policy.RestrictEdit = value
			case "write":
				policy.RestrictWrite = value
			case "patch":
				policy.RestrictPatch = value
			}
		}
	}
	return policy, nil
}

// policyMap converts a decoded nested mapping to a string-keyed map.
func policyMap(raw any) (map[string]any, bool) {
	switch value := raw.(type) {
	case map[string]any:
		return value, true
	case map[any]any:
		converted := make(map[string]any, len(value))
		for key, item := range value {
			text, ok := key.(string)
			if !ok {
				return nil, false
			}
			converted[text] = item
		}
		return converted, true
	}
	return nil, false
}

// validateWorkspaceHostPolicy checks that the policy has at least one
// protection and that every protected-path glob is valid.
func validateWorkspaceHostPolicy(policy workspaceHostPolicy) error {
	for i, glob := range policy.ProtectedPaths {
		if strings.ContainsAny(glob, "\x00\r\n") {
			return fmt.Errorf("protected_paths[%d] contains control characters", i)
		}
	}
	if _, err := protect.Compile(policy.ProtectedPaths); err != nil {
		return fmt.Errorf("protected_paths: %w", err)
	}
	if !policy.hasProtection() {
		return errors.New("at least one protection is required: a non-empty protected_paths entry or a restrict entry set to true")
	}
	return nil
}
