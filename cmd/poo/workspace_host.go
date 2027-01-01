package main

import (
	"bytes"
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
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	clicontract "github.com/sdougbrown/cli-contract"
	"gopkg.in/yaml.v3"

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
    - "/srv/project/**/.env"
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
credential, never its value; the variable must be set and hold a value with
no whitespace or control characters. --root names the workspace root and
defaults to the current directory.
--settings FILE is required and names the host-policy file.
It is the only shared flag accepted; every other shared flag is refused.
No flag takes a credential value.

A host that cannot provide contained process-tree teardown refuses to start.
On Linux that means the bubblewrap executor; native macOS and Windows
containment is deferred. SIGINT and SIGTERM close the host, cancel active
calls and remove the Unix socket the host created.`

// workspaceHostSynopsis is the exact invocation of `poo workspace host`.
const workspaceHostSynopsis = "poo workspace host --listen ADDRESS --credential-env ENV [--root DIR] --settings FILE"

// workspaceHostHelpRequested reports whether argv asks for the workspace
// host leaf help in any spelling or shared-flag placement the parser accepts.
// It parses argv against a stub copy of the declared app that cannot run a
// handler. Value consumption and the -- terminator keep the parser's rules.
// The rendered workspace host usage identifies a leaf help request.
func workspaceHostHelpRequested(args []string) bool {
	if !mayRequestWorkspaceHostHelp(args) {
		return false
	}
	var stdout bytes.Buffer
	if code := clicontract.Run(workspaceHostHelpProbeApp(), pooAdapter{}, args, &stdout, io.Discard); code != 0 {
		return false
	}
	return strings.Contains(stdout.String(), "\nUsage:\n  poo workspace host ")
}

// mayRequestWorkspaceHostHelp keeps the probe off ordinary invocations: a
// workspace host help path names both commands and a help spelling.
func mayRequestWorkspaceHostHelp(args []string) bool {
	var workspace, host, help bool
	for _, arg := range args {
		switch {
		case arg == "workspace":
			workspace = true
		case arg == "host":
			host = true
		case arg == "help", strings.Contains(arg, "help"), strings.HasPrefix(arg, "-h"):
			help = true
		}
	}
	return workspace && host && help
}

// workspaceHostHelpProbeApp copies the declared app with every leaf handler
// replaced, so the parser can classify argv without side effects.
func workspaceHostHelpProbeApp() *clicontract.App {
	app := pooApp(io.Discard)
	probe := *app
	probe.Commands = make([]*clicontract.Command, len(app.Commands))
	for i, command := range app.Commands {
		probe.Commands[i] = workspaceHostHelpProbeCommand(command)
	}
	return &probe
}

func workspaceHostHelpProbeCommand(command *clicontract.Command) *clicontract.Command {
	probe := *command
	if len(command.Subcommands) > 0 {
		probe.Subcommands = make([]*clicontract.Command, len(command.Subcommands))
		for i, sub := range command.Subcommands {
			probe.Subcommands[i] = workspaceHostHelpProbeCommand(sub)
		}
		return &probe
	}
	probe.Handle = func(context.Context, clicontract.Invocation, io.Writer) (any, error) {
		return nil, errWorkspaceHostHelpProbe
	}
	probe.Raw = nil
	probe.Stream = nil
	return &probe
}

var errWorkspaceHostHelpProbe = errors.New("workspace host help probe dispatched")

// printWorkspaceHostHelp prints the leaf help users see: the declared flags
// plus the required --settings shared flag, without the shared flags this
// command refuses.
func printWorkspaceHostHelp(stdout io.Writer) {
	var b strings.Builder
	b.WriteString(workspaceHostLong)
	b.WriteString("\n\nUsage:\n  ")
	b.WriteString(workspaceHostSynopsis)
	b.WriteString("\n\nFlags:\n")
	flags := append([]clicontract.Flag{{
		Name:  "settings",
		Kind:  clicontract.String,
		Usage: "Host-policy file (required; the only shared flag accepted)",
	}}, workspaceHostCommand(io.Discard).Flags...)
	sort.Slice(flags, func(i, j int) bool { return flags[i].Name < flags[j].Name })
	for _, flag := range flags {
		label := "--" + flag.Name
		if flag.Kind == clicontract.String {
			if flag.Name == "settings" {
				label += " FILE"
			} else {
				label += " string"
			}
		}
		fmt.Fprintf(&b, "  %-28s %s\n", label, flag.Usage)
	}
	b.WriteString("  -h, --help                   help for host\n")
	fmt.Fprint(stdout, b.String())
}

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
	policyPath, err := workspaceHostSettingsPath(settingsPath)
	if err != nil {
		return workspaceHostOptions{}, err
	}
	policy, err := loadWorkspaceHostPolicy(policyPath)
	if err != nil {
		return workspaceHostOptions{}, err
	}
	credential, ok := os.LookupEnv(credentialEnv)
	if !ok || credential == "" {
		return workspaceHostOptions{}, fmt.Errorf("credential environment variable %q is unset or empty", credentialEnv)
	}
	if !validWorkspaceHostCredential(credential) {
		return workspaceHostOptions{}, fmt.Errorf("credential environment variable %q contains whitespace or control characters that cannot round-trip in the Authorization header", credentialEnv)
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

// validWorkspaceHostCredential reports whether a credential can round-trip
// unchanged through an HTTP Authorization header. It never trims a value.
func validWorkspaceHostCredential(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// workspaceHostSettingsPath expands a leading ~ without cleaning the rest of
// the path, so symlink and .. components reach the OS as the user named them.
func workspaceHostSettingsPath(named string) (string, error) {
	if named != "~" && !strings.HasPrefix(named, "~/") {
		return named, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("--settings %s: %w", named, err)
	}
	if named == "~" {
		return home, nil
	}
	return home + string(filepath.Separator) + named[2:], nil
}

// resolveWorkspaceHostRoot resolves the workspace root to the canonical
// absolute directory the host serves. An empty root means the current
// working directory. A relative root resolves against the process's physical
// working directory, not a logical PWD. The named path reaches the filesystem
// before any cleaning, so symlinks and .. resolve as the OS resolves them.
func resolveWorkspaceHostRoot(root string) (string, error) {
	named := root
	if root == "" || !filepath.IsAbs(root) {
		working, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolving the current directory: %w", err)
		}
		physical, err := filepath.EvalSymlinks(working)
		if err != nil {
			return "", fmt.Errorf("resolving the current directory: %w", err)
		}
		if root == "" {
			root = physical
		} else {
			root = physical + string(filepath.Separator) + root
		}
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		if named == "" {
			named = root
		}
		return "", fmt.Errorf("--root %q: %w", named, err)
	}
	if !filepath.IsAbs(resolved) {
		return "", fmt.Errorf("--root %q resolved to a non-absolute path", named)
	}
	if hasWorkspaceHostControl(resolved) {
		return "", fmt.Errorf("workspace root %q contains control characters", resolved)
	}
	if !utf8.ValidString(resolved) {
		return "", fmt.Errorf("workspace root %q is not valid UTF-8", resolved)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("--root %q: %w", named, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("--root %q is not a directory", named)
	}
	return resolved, nil
}

// hasWorkspaceHostControl reports whether a path carries a control rune
// that would break the single startup line.
func hasWorkspaceHostControl(path string) bool {
	for _, r := range path {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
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
	if err := writeWorkspaceHostStartupLine(stdout, h.Addr(), opts.root); err != nil {
		return errors.Join(fmt.Errorf("writing startup line: %w", err), closeWorkspaceHost(h))
	}
	serveErr := h.Serve(ctx)
	return errors.Join(serveErr, closeWorkspaceHost(h))
}

// writeWorkspaceHostStartupLine writes the one startup line with SIGPIPE
// ignored for the write only. A broken pipe returns a write error, so the
// host can close and remove its socket instead of dying by signal.
func writeWorkspaceHostStartupLine(stdout io.Writer, address, root string) error {
	signal.Ignore(syscall.SIGPIPE)
	defer signal.Reset(syscall.SIGPIPE)
	_, err := fmt.Fprintf(stdout, "listening on %s (root %s)\n", address, root)
	return err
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

// decodeWorkspaceHostPolicy decodes one complete policy document by file
// extension. Every format is validated before its values reach a map.
// Duplicate members, extra YAML documents, non-string keys and unsupported
// tags cannot collapse into an accepted policy.
func decodeWorkspaceHostPolicy(path string, data []byte) (map[string]any, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
		doc, err := decodeWorkspaceHostJSONPolicy(data)
		if err != nil {
			return nil, fmt.Errorf("not valid JSON: %w", err)
		}
		return doc, nil
	case ".yaml", ".yml":
		doc, err := decodeWorkspaceHostYAMLPolicy(data)
		if err != nil {
			return nil, fmt.Errorf("not valid YAML: %w", err)
		}
		return doc, nil
	case ".toml":
		var doc map[string]any
		if err := toml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("not valid TOML: %w", err)
		}
		if doc == nil {
			return nil, errors.New("the policy must be a mapping")
		}
		return doc, nil
	default:
		return nil, errors.New("file extension must be .yaml, .yml, .json or .toml")
	}
}

// decodeWorkspaceHostJSONPolicy parses one JSON document from its token
// stream, rejecting duplicate member names at every level and trailing data.
// The raw text is validated before decoding so malformed encodings cannot be
// replaced before schema validation.
func decodeWorkspaceHostJSONPolicy(data []byte) (map[string]any, error) {
	if err := validateWorkspaceHostJSONText(data); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	value, err := decodeWorkspaceHostJSONValue(dec, "the policy")
	if err != nil {
		return nil, err
	}
	if token, err := dec.Token(); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("trailing data after the policy document: %w", err)
		}
		return nil, fmt.Errorf("trailing data after the policy document (unexpected %v)", token)
	}
	doc, ok := value.(map[string]any)
	if !ok || doc == nil {
		return nil, errors.New("the policy must be a mapping")
	}
	return doc, nil
}

// validateWorkspaceHostJSONText refuses invalid UTF-8 bytes and unpaired
// UTF-16 surrogate escapes before encoding/json can replace them with U+FFFD.
// A valid surrogate pair, an explicit \ufffd escape and a literal U+FFFD stay
// valid.
func validateWorkspaceHostJSONText(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("the document contains invalid UTF-8")
	}
	inString := false
	for i := 0; i < len(data); i++ {
		switch {
		case !inString:
			if data[i] == '"' {
				inString = true
			}
		case data[i] == '"':
			inString = false
		case data[i] == '\\':
			i++
			if i >= len(data) {
				return nil
			}
			if data[i] != 'u' {
				continue
			}
			r, ok := workspaceHostJSONHex4(data, i+1)
			if !ok {
				return nil
			}
			i += 4
			if r >= 0xD800 && r <= 0xDBFF {
				if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
					return fmt.Errorf("unpaired UTF-16 surrogate \\u%04x", r)
				}
				low, ok := workspaceHostJSONHex4(data, i+3)
				if !ok || low < 0xDC00 || low > 0xDFFF {
					return fmt.Errorf("unpaired UTF-16 surrogate \\u%04x", r)
				}
				i += 6
			} else if r >= 0xDC00 && r <= 0xDFFF {
				return fmt.Errorf("unpaired UTF-16 surrogate \\u%04x", r)
			}
		}
	}
	return nil
}

// workspaceHostJSONHex4 reads four hexadecimal digits starting at start.
func workspaceHostJSONHex4(data []byte, start int) (rune, bool) {
	if start < 0 || start+4 > len(data) {
		return 0, false
	}
	var r rune
	for _, b := range data[start : start+4] {
		r <<= 4
		switch {
		case b >= '0' && b <= '9':
			r |= rune(b - '0')
		case b >= 'a' && b <= 'f':
			r |= rune(b-'a') + 10
		case b >= 'A' && b <= 'F':
			r |= rune(b-'A') + 10
		default:
			return 0, false
		}
	}
	return r, true
}

// decodeWorkspaceHostJSONValue reads one JSON value from dec. where names
// the enclosing object or array for duplicate-key messages.
func decodeWorkspaceHostJSONValue(dec *json.Decoder, where string) (any, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return token, nil
	}
	switch delim {
	case '{':
		object := make(map[string]any)
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, errors.New("object member names must be strings")
			}
			if _, exists := object[key]; exists {
				return nil, fmt.Errorf("duplicate key %q in %s", key, where)
			}
			value, err := decodeWorkspaceHostJSONValue(dec, where+"."+key)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return object, nil
	case '[':
		var array []any
		for dec.More() {
			value, err := decodeWorkspaceHostJSONValue(dec, where+"[]")
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return array, nil
	default:
		return nil, fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

// decodeWorkspaceHostYAMLPolicy decodes exactly one YAML document into yaml
// nodes and converts them with strict key, tag and scalar validation.
func decodeWorkspaceHostYAMLPolicy(data []byte) (map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var node yaml.Node
	if err := dec.Decode(&node); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the policy must be a mapping")
		}
		return nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, fmt.Errorf("trailing data after the policy document: %w", err)
		}
		return nil, errors.New("multiple documents are not allowed; the policy must be one document")
	}
	value, err := workspaceHostYAMLNodeValue(&node, make(map[*yaml.Node]bool))
	if err != nil {
		return nil, err
	}
	doc, ok := value.(map[string]any)
	if !ok || doc == nil {
		return nil, errors.New("the policy must be a mapping")
	}
	return doc, nil
}

// workspaceHostYAMLNodeValue converts one YAML node, rejecting non-string
// keys, duplicate keys, unsupported tags and alias targets that fail the
// same checks. resolving tracks alias targets on the active path.
func workspaceHostYAMLNodeValue(node *yaml.Node, resolving map[*yaml.Node]bool) (any, error) {
	if node == nil {
		return nil, errors.New("empty YAML node")
	}
	switch node.Kind {
	case yaml.DocumentNode:
		if len(node.Content) != 1 {
			return nil, errors.New("the policy must be a mapping")
		}
		return workspaceHostYAMLNodeValue(node.Content[0], resolving)
	case yaml.AliasNode:
		if node.Alias == nil {
			return nil, fmt.Errorf("alias %q has no target", node.Value)
		}
		if resolving[node.Alias] {
			return nil, fmt.Errorf("cyclic alias %q", node.Value)
		}
		resolving[node.Alias] = true
		value, err := workspaceHostYAMLNodeValue(node.Alias, resolving)
		delete(resolving, node.Alias)
		return value, err
	case yaml.ScalarNode:
		switch node.Tag {
		case "!!str":
			var value string
			if err := node.Decode(&value); err != nil {
				return nil, err
			}
			return value, nil
		case "!!bool":
			var value bool
			if err := node.Decode(&value); err != nil {
				return nil, err
			}
			return value, nil
		case "!!int":
			var value int64
			if err := node.Decode(&value); err != nil {
				return nil, err
			}
			return value, nil
		case "!!float":
			var value float64
			if err := node.Decode(&value); err != nil {
				return nil, err
			}
			return value, nil
		case "!!null":
			return nil, nil
		default:
			return nil, fmt.Errorf("unsupported YAML tag %s", node.Tag)
		}
	case yaml.SequenceNode:
		if node.Tag != "" && node.Tag != "!!seq" {
			return nil, fmt.Errorf("unsupported YAML tag %s", node.Tag)
		}
		list := make([]any, 0, len(node.Content))
		for _, item := range node.Content {
			value, err := workspaceHostYAMLNodeValue(item, resolving)
			if err != nil {
				return nil, err
			}
			list = append(list, value)
		}
		return list, nil
	case yaml.MappingNode:
		if node.Tag != "" && node.Tag != "!!map" {
			return nil, fmt.Errorf("unsupported YAML tag %s", node.Tag)
		}
		object := make(map[string]any)
		for i := 0; i+1 < len(node.Content); i += 2 {
			keyValue, err := workspaceHostYAMLNodeValue(node.Content[i], resolving)
			if err != nil {
				return nil, err
			}
			key, ok := keyValue.(string)
			if !ok {
				return nil, fmt.Errorf("mapping keys must be strings, found %T", keyValue)
			}
			if _, exists := object[key]; exists {
				return nil, fmt.Errorf("duplicate key %q", key)
			}
			value, err := workspaceHostYAMLNodeValue(node.Content[i+1], resolving)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		return object, nil
	default:
		return nil, fmt.Errorf("unsupported YAML node kind %d", node.Kind)
	}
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
