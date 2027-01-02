// Package depcheck enforces the poo dependency rules on non-test imports.
//
//   - the core package may import the standard library, plus the prompt,
//     decide, scopeschema and jobspec packages
//   - the prompt, prompt/agentsmd, decide and wire/protocol packages may
//     import the standard library only
//   - the skill package may import the standard library, the prompt package,
//     the skill/mention package and the YAML decoder, and no other package
//     of this module
//   - the skill/mention package may import the standard library only, for
//     a client marks the mentions in a draft by the rule the session reads
//   - the wire package may import the core package, the permission
//     package, the session package and the wire/protocol package
//   - the wire/conformance package may import the standard library and
//     the wire/protocol package, for it is a client of the contract
//   - the client package may import the standard library and the
//     wire/protocol package, and nothing else of the module, for it is the
//     one connection every Go client talks through
//   - the client/base package may import the standard library only, for it
//     holds the intent table and the keymap every client reads as data
//   - the viewhost package may import the standard library, the core
//     package, the wire package, the wire/protocol package, the client and
//     client/base packages, the settings schema and the umpire evaluator:
//     it implements the wire's view seam over a session it reads in
//     process, and judges its forms with the evaluator the client holds.
//     Its plugin package may add the Starlark interpreter, which runs the
//     person's UI plugins
//   - the config/schema package may import the standard library only, for
//     it holds the settings schema as data a reader evaluates without
//     linking the settings package
//   - the provider/catalog package may import the standard library and the
//     core package, and no transport
//   - the perm package may import the standard library, the core package
//     and the protect package, for the policy resolves a call's path with
//     the same resolver the tools use
//   - the perm/decide package may import the standard library, the core
//     package, the perm package and the decide package
//   - the hook package may import the standard library, the core
//     package, the decide package, the exec package and the urlnorm
//     package, for a hook's questions are the decision model's, its
//     probes run on an executor, and a command prefix is judged by the
//     same grammar a permission rule reads
//   - the session package may import the standard library, the core
//     package and the decide package
//   - the session/sqlite package may import the standard library, the
//     core package, the session package and the packages outside the
//     module that hold the SQLite driver, for it is the opt-in store a
//     binary links and registers by the settings' store name
//   - the session/remotewire package may import the standard library,
//     the core package and the session package. It holds the JSON
//     vocabulary a remote session store service and its client share
//   - the session/remoteserve package may import the standard library,
//     the core package, the session package and the shared wire
//     vocabulary. It is the HTTP handler over a store backend and
//     carries no SQL or store client of its own
//   - the session/remote package may import the standard library, the
//     core package, the session package and the shared wire vocabulary.
//     It is the HTTP client store, and carries no SQL or service
//     handler of its own
//   - the session/storetest package may import the standard library,
//     the core package and the session package. It holds the shared
//     store contract suite, and carries no store implementation or
//     network client of its own
//   - the server/standard package may import the server package and the
//     tools, executors, launchers and profiles it composes, with their
//     closure, and no client or UI package: it is the composition
//     cmd/poo and embedders share, and reaches the wire only through server
//   - the server/standard/sqlite package may import the settings, the
//     session package and the session/sqlite store it registers
//   - the server/standard/remote package may import the settings, the
//     session package and the session/remote store it registers
//   - the tool/cliregistry package may import the standard library, the core
//     package, the cli package, the prompt package, the decide package, the
//     bash package, the arguments' shared JSON rules and the packages outside
//     the module that hold a cli registry
//   - the tool/callmcp package may import the standard library, the core
//     package, the cli package, the prompt package, the mcp client, the
//     cap and schema renderers and the arguments' shared JSON rules, for it
//     is the tool over the client and names the entries a session's search
//     returns
//   - the cli package may import the standard library, the prompt package
//     and the packages outside the module that hold a cli registry
//   - the feed package may import the standard library, the exec package,
//     the scopeschema package and the packages outside the module that
//     hold a cli registry, and no other package of this module: the
//     manifests are the feed package's, and the types a session runs are
//     the core's
//   - the scopeschema package may import the standard library only, for it
//     holds the rules a feed's scope schema answers to
//   - jobspec holds the job action rules and may import only the standard library
//   - the mcp/manifest package may import the standard library, the exec
//     package and the feed package, plus the packages outside the module
//     that hold a cli registry: an mcp manifest's resource feed carries a
//     feed's filter, and its templates carry a session reference
//   - the mcp/wire package may import the standard library only, for it
//     holds the vocabulary a server's tools and answers travel in: a reader
//     of the tools names it without linking the client that speaks the
//     protocol
//   - the mcp package, the client itself, may import the standard
//     library, the core package, the exec package, the feed package, the
//     mcp manifests, the wire vocabulary and the SDK it wraps: it is the
//     one package that imports the go-sdk, so a binary that links no
//     launcher for it never links the SDK at all
//   - the lsp/manifest package may import the standard library, the exec
//     package and the mcp manifests' template grammar: an lsp manifest's
//     launch resolves the same ${NAME} and ${session:id} an mcp
//     manifest's does, one grammar across the manifest families
//   - the lsp package, the client itself, may import the standard
//     library, the exec package and the lsp manifests: it launches the
//     declared servers with the environment the exec package's rules
//     scrub, and holds no SDK
//   - the server package may import the packages it composes: the core,
//     the settings, the profiles, the hooks, the executors, the
//     permission policy, the sessions, the catalogs, the feeds, the lsp
//     client and the wire
//   - the exec package may import the standard library only, and the
//     exec/bwrap package may import the exec package
//   - the protect package may import the standard library only
//   - the caps package may import the standard library only
//   - the schematext package may import the standard library and the
//     cli-registry schema package: it renders a schema's findings for
//     the model, for the core's own schema check and for the registered
//     tools' check alike
//
// The import graph comes from "go list -e -deps -json", and the toolchain
// decides what counts as the standard library. The rules cover each checked
// package's whole dependency closure. A violation is reported against the
// package that makes the offending direct import.
//
// The check reads the host build configuration: files excluded by GOOS,
// GOARCH, CGO_ENABLED or build tags (taken from GOFLAGS) are not seen, and
// neither are files marked "//go:build ignore".
//
// A checked package whose directory does not exist, or holds no non-test Go
// files, is skipped.
package depcheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Checker enforces the dependency rules of one module.
type Checker struct {
	// ModuleRoot is the directory that holds the module's go.mod.
	ModuleRoot string
	// ModulePath is the module's import path, e.g. github.com/sdougbrown/poo.
	ModulePath string
}

// Result is what a check found.
type Result struct {
	// Findings holds one sorted, deduplicated message per problem:
	//
	//	P imports X
	//	cannot resolve X (imported by P)
	//	cannot check P: reason
	Findings []string
	// Skipped names the checked packages that were not checked, and why.
	Skipped []string
}

// rule limits what one package, and everything it pulls in, may import.
type rule struct {
	path    string
	allowed []string // module-internal imports permitted besides the standard library
	// external permits the packages outside the module, so a package may
	// have third-party dependencies of its own. A rule without it keeps
	// its closure inside the module and the standard library.
	external bool
}

func (c Checker) rules() []rule {
	m := c.ModulePath
	return []rule{
		{path: m + "/core", allowed: []string{m + "/core/prompt", m + "/core/decide", m + "/internal/schematext", m + "/internal/scopeschema", m + "/internal/jobspec", m + "/internal/jsonutil", "github.com/sdougbrown/cli-registry/schema"}},
		{path: m + "/core/prompt"},
		{path: m + "/core/prompt/agentsmd"},
		{path: m + "/ext/skill", allowed: []string{m + "/core/prompt", m + "/ext/skill/mention"}, external: true},
		{path: m + "/ext/skill/mention"},
		{path: m + "/core/decide"},
		{path: m + "/wire/protocol"},
		{path: m + "/wire", allowed: []string{m + "/core", m + "/safety/perm", m + "/session", m + "/wire/protocol"}},
		{path: m + "/wire/conformance", allowed: []string{m + "/wire/protocol"}},
		{path: m + "/wire/websocket", allowed: []string{m + "/wire", m + "/wire/protocol"}, external: true},
		// The one connection every Go client talks through: the wire
		// contract, the standard library, the base data the intents and
		// keymap are, and the evaluator that judges the table — so a
		// client links the connection and its own decisions without the
		// serving side of poo.
		{path: m + "/client", allowed: []string{m + "/wire/protocol", m + "/client/base", "github.com/umpire-tools/umpire-go"}},
		// The intent table and the keymap, embedded as data: a client in any
		// language reads the same bytes, so nothing of the module comes with
		// them.
		{path: m + "/client/base"},
		// The settings schema, embedded as data: a view host's settings
		// form carries the same rules the settings check is generated
		// from, without linking the settings package.
		{path: m + "/config/schema"},
		// The view host: it serves the view surface the wire links it
		// for, from the session's live state and the client contract's
		// own derivations, data and evaluator, and draws its chrome
		// through the shared text filter. The wire and the core come in
		// because the host implements the wire's seam and reads the
		// session in process; nothing of the serving side beyond them
		// does. Its forms embed the settings schema and the session
		// form's, and judge a submit with the umpire evaluator; the
		// settings themselves are read through the wire, never linked.
		{
			path: m + "/ui/viewhost",
			// The shared text filter is the doors' package's, and its
			// terminal-width reading pulls the width modules it needs.
			// The footer's segments are the shared builder the doors
			// read, and the git reader is the shared reading of a
			// repository the doors' footers render. The plugin runtime
			// brings the Starlark interpreter:
			// the language, its json module and its struct type, the
			// compiler and resolver behind them, and the system calls
			// its integer representation maps memory with.
			allowed: []string{m + "/core", m + "/wire", m + "/wire/protocol", m + "/client", m + "/client/base", m + "/internal/sanitize", m + "/internal/footer", m + "/internal/gitstatus",
				m + "/config/schema", "github.com/umpire-tools/umpire-go",
				"github.com/charmbracelet/x/ansi", "github.com/charmbracelet/x/ansi/parser",
				"github.com/clipperhouse/displaywidth", "github.com/clipperhouse/uax29/v2/graphemes",
				"github.com/mattn/go-runewidth", "github.com/lucasb-eyer/go-colorful",
				m + "/ui/viewhost/plugin",
				"go.starlark.net/starlark", "go.starlark.net/starlarkstruct", "go.starlark.net/lib/json",
				"go.starlark.net/syntax", "go.starlark.net/resolve",
				"go.starlark.net/internal/compile", "go.starlark.net/internal/spell",
				"golang.org/x/sys/unix"},
		},
		{path: m + "/provider/catalog", allowed: []string{m + "/core"}},
		{path: m + "/provider/internal/support", allowed: []string{m + "/core"}},
		// The request-shape half the wire APIs share: the stable key
		// order a fork preserves, the parameters merged into a body,
		// and the policy for the provider data a request may carry.
		{path: m + "/provider/internal/transport", allowed: []string{m + "/core"}},
		// The Responses API's wire half composes the failure table, the
		// SSE framing and the fork's body rewrite, and nothing but the
		// core beyond them.
		{path: m + "/provider/internal/responses", allowed: []string{m + "/core", m + "/provider/internal/support", m + "/provider/internal/transport"}},
		// The Chat Completions API's wire half composes the same, and
		// the text repairs a model's answer may need, and nothing but
		// the core beyond them.
		{path: m + "/provider/internal/chat", allowed: []string{m + "/core", m + "/provider/internal/support", m + "/provider/internal/transport"}},
		// The Messages API's wire half composes the same as its two
		// siblings, and nothing but the core beyond them.
		{path: m + "/provider/internal/anthropic", allowed: []string{m + "/core", m + "/provider/internal/support", m + "/provider/internal/transport"}},
		{path: m + "/safety/perm", allowed: []string{m + "/core", m + "/internal/fileio", m + "/internal/urlnorm", m + "/safety/protect"}},
		{path: m + "/safety/perm/decide", allowed: []string{m + "/core", m + "/safety/perm", m + "/core/decide"}},
		// The hook package: the core's own words, the decision model a
		// question is asked of, the executor a probe runs on, and the URL
		// grammar a command prefix is judged by, which the permission
		// engine reads too.
		{path: m + "/safety/hook", allowed: []string{m + "/core", m + "/core/decide", m + "/safety/exec", m + "/internal/urlnorm"}},
		{path: m + "/session", allowed: []string{m + "/core", m + "/core/decide"}},
		// The SQLite-backed store: the opt-in alternative to the file
		// store, a binary links it and registers it by the settings'
		// store name. It may reach the driver, and nothing else outside
		// the module.
		{path: m + "/session/sqlite", allowed: []string{m + "/core", m + "/session"}, external: true},
		// The wire vocabulary a remote session store service and its client
		// share: the envelope, DTOs and paths. It imports nothing beyond
		// the core and session packages.
		{path: m + "/session/remotewire", allowed: []string{m + "/core", m + "/session"}},
		// The remote session store service: the HTTP handler, bearer-token
		// auth and backend interface. It reaches only the core, session and
		// shared wire vocabulary.
		{path: m + "/session/remoteserve", allowed: []string{m + "/core", m + "/session", m + "/session/remotewire"}},
		// The remote session store client: the HTTP client store over the
		// shared wire vocabulary. It reaches only the core, session and
		// shared wire vocabulary, and no service handler or SQL.
		{path: m + "/session/remote", allowed: []string{m + "/core", m + "/session", m + "/session/remotewire"}},
		// The shared session store contract suite: every backend runs the
		// same portable scenarios, so the suite reaches only the core and
		// session packages and links no store implementation or network.
		{path: m + "/session/storetest", allowed: []string{m + "/core", m + "/session"}},
		{path: m + "/safety/exec"},
		{path: m + "/safety/exec/bwrap", allowed: []string{m + "/safety/exec"}},
		{path: m + "/safety/protect"},
		{path: m + "/internal/fileio", allowed: []string{m + "/core", m + "/safety/protect"}},
		{path: m + "/internal/caps"},
		{path: m + "/internal/jsonutil"},
		{path: m + "/internal/tokenize"},
		{path: m + "/internal/schematext", allowed: []string{"github.com/sdougbrown/cli-registry/schema"}},
		{path: m + "/ext/cli", allowed: []string{m + "/core/prompt", m + "/internal/schematext"}, external: true},
		{path: m + "/internal/feedrecord"},
		{path: m + "/ext/feed", allowed: []string{m + "/safety/exec", m + "/internal/feedrecord", m + "/internal/scopeschema"}, external: true},
		// An mcp manifest's resource feed carries a feed's filter, and its
		// templates carry the session reference the exec package validates.
		{path: m + "/ext/mcp/manifest", allowed: []string{m + "/safety/exec", m + "/ext/feed"}, external: true},
		// An lsp manifest's launch resolves the same templates an mcp
		// manifest's does, through the same grammar — which reaches the
		// cli-registry manifest scanner and the TOML decoder beside it.
		{path: m + "/ext/lsp/manifest", allowed: []string{m + "/safety/exec", m + "/ext/mcp/manifest", "github.com/sdougbrown/cli-registry", "github.com/sdougbrown/cli-registry/manifest", "github.com/sdougbrown/cli-registry/schema", "github.com/umpire-tools/umpire-go", "github.com/pelletier/go-toml/v2"}, external: true},
		// The lsp client: it launches the declared servers with the
		// environment the exec package's rules scrub, and it holds no
		// SDK — the protocol is hand-rolled on the standard library.
		// Its closure carries the manifest grammar's external packages,
		// and its answers travel in the wire vocabulary.
		{path: m + "/ext/lsp", allowed: []string{m + "/safety/exec", m + "/ext/lsp/manifest", m + "/ext/lsp/wire"}, external: true},
		// The vocabulary the lsp answers travel in: the standard library
		// alone, so a reader of the answers names them without linking
		// the client that speaks the protocol.
		{path: m + "/ext/lsp/wire"},
		// The vocabulary a server's tools and answers travel in: the
		// standard library alone, so a reader of the tools names them
		// without linking the client that speaks the protocol.
		{path: m + "/ext/mcp/wire"},
		// The client itself: it launches the declared servers with the
		// environment the exec package's rules scrub, and it wraps the
		// SDK alone, so no other package may reach the SDK through it.
		// The client itself: it launches the declared servers with the
		// environment the exec package's rules scrub, its resource feeds run
		// as the core's feed runners, and it wraps the SDK alone, so no other
		// package may reach the SDK through it.
		{path: m + "/ext/mcp", allowed: []string{m + "/core", m + "/safety/exec", m + "/ext/feed", m + "/ext/mcp/manifest", m + "/ext/mcp/wire"}, external: true},
		{path: m + "/internal/scopeschema"},
		{path: m + "/internal/jobspec"},
		{
			path: m + "/server",
			allowed: []string{
				m + "/core",
				m + "/ext/cli",
				m + "/ext/compact/handoff",
				m + "/ext/compact/internal/cut",
				m + "/ext/compact/mine",
				m + "/ext/compact/native",
				m + "/ext/compact/pointer",
				m + "/ext/compact/summary",
				m + "/config",
				// The settings package's models-file reader: one foreign
				// format translated into the core vocabulary.
				m + "/config/internal/piimport",
				// The embed client the settings resolve for an embed role.
				m + "/provider/embed",
				m + "/core/decide",
				m + "/safety/exec",
				m + "/ext/feed",
				m + "/internal/feedrecord",
				// The hook package: the policies the settings compile, and
				// the question a session's points ask.
				m + "/safety/hook",
				m + "/internal/caps",
				// The per-user directory the settings discovery and the
				// TUI's theme override share, without loading settings.
				m + "/internal/configdir",
				// The mcp manifests the settings load: the declarations a
				// session's servers are selected from.
				m + "/ext/mcp/manifest",
				// The lsp manifests the settings load: the declarations a
				// session's servers are selected from.
				m + "/ext/lsp/manifest",
				// The vocabulary a server's tools and answers travel in: the
				// per-server views the settings read name it, so the snapshot
				// and the dispatch read the same views.
				m + "/ext/mcp/wire",
				// The answers' own vocabulary: the locator seam's rows, read
				// without the client that speaks the protocol.
				m + "/ext/lsp/wire",
				m + "/safety/perm",
				m + "/safety/perm/decide",
				m + "/config/profile",
				m + "/core/prompt",
				// The loader the settings' project-prompt key reads: the
				// prompt's own package holds the sections, and the loader
				// holds the working directory's instructions for one.
				m + "/core/prompt/agentsmd",
				// The skills catalog: what the person can do, and the
				// section that names it.
				m + "/ext/skill",
				m + "/safety/protect",
				m + "/provider/catalog",
				// The wire-agnostic half of an HTTP transport: the
				// failure table, the retry policy and the SSE scanner a
				// transport composes.
				m + "/provider/internal/support",
				// The request-shape half the wire APIs share: the
				// stable key order a fork preserves, the parameters
				// merged into a body, and the policy for the provider
				// data a request may carry.
				m + "/provider/internal/transport",
				// The Responses API's wire half: the request shape, the
				// input items, the event stream and the compaction
				// items the Codex transport composes.
				m + "/provider/internal/responses",
				// The Chat Completions API's wire half: the request
				// shape, the messages, the event stream and the text
				// repairs an OpenAI-compatible transport composes.
				m + "/provider/internal/chat",
				// The Messages API's wire half: the request shape,
				// the content blocks, the event stream and the
				// thinking signatures an Anthropic-compatible
				// transport composes.
				m + "/provider/internal/anthropic",
				// The settings package builds a Codex transport and
				// reads pi's credential for it, so the server reaches
				// both through the build.
				m + "/provider/codex",
				// The transports the build composes for the
				// catalog's models: the Chat Completions one, the
				// Responses one and the Messages one.
				m + "/provider/openai",
				m + "/provider/responses",
				m + "/provider/anthropic",
				m + "/provider/claudeagent",
				m + "/provider/ollamacloud",
				m + "/provider/auth",
				m + "/session",
				m + "/wire",
				m + "/wire/protocol",
			},
			external: true,
		},
		// The standard composition: the tools, executors, launchers and profiles
		// cmd/poo serves with. It reaches the wire only through the server package.
		{
			path: m + "/server/standard",
			allowed: []string{
				m + "/config",
				m + "/config/internal/piimport",
				m + "/config/profile",
				m + "/config/profile/base",
				m + "/config/profile/code",
				m + "/config/profile/lite",
				m + "/config/profile/search",
				m + "/config/profile/sync",
				m + "/core",
				m + "/core/decide",
				m + "/core/prompt",
				m + "/core/prompt/agentsmd",
				m + "/ext/cli",
				m + "/ext/codemode",
				m + "/ext/codemode/internal/script",
				m + "/ext/codemode/quickjs",
				m + "/ext/codemode/starlark",
				m + "/ext/compact/handoff",
				m + "/ext/compact/internal/cut",
				m + "/ext/compact/mine",
				m + "/ext/compact/native",
				m + "/ext/compact/pointer",
				m + "/ext/compact/summary",
				m + "/ext/feed",
				m + "/ext/lsp",
				m + "/ext/lsp/manifest",
				m + "/ext/lsp/wire",
				m + "/ext/mcp",
				m + "/ext/mcp/manifest",
				m + "/ext/mcp/wire",
				m + "/ext/skill",
				m + "/internal/caps",
				m + "/internal/configdir",
				m + "/internal/envelope",
				m + "/internal/feedrecord",
				m + "/internal/diff",
				m + "/internal/fileio",
				m + "/internal/jsonutil",
				m + "/internal/tokenize",
				m + "/provider/anthropic",
				m + "/provider/auth",
				m + "/provider/catalog",
				m + "/provider/claudeagent",
				m + "/provider/ollamacloud",
				m + "/provider/codex",
				m + "/provider/embed",
				m + "/provider/internal/anthropic",
				m + "/provider/internal/chat",
				m + "/provider/internal/responses",
				m + "/provider/internal/support",
				m + "/provider/internal/transport",
				m + "/provider/openai",
				m + "/provider/responses",
				m + "/safety/exec",
				m + "/safety/exec/bwrap",
				m + "/safety/hook",
				m + "/safety/perm",
				m + "/safety/perm/decide",
				m + "/safety/protect",
				m + "/server",
				m + "/session",
				m + "/tool/bash",
				m + "/tool/callmcp",
				m + "/tool/cliregistry",
				m + "/tool/codegraph",
				m + "/tool/codemode",
				m + "/tool/edit",
				m + "/tool/fetch",
				m + "/tool/finish",
				m + "/tool/grep",
				m + "/tool/history",
				m + "/tool/outline",
				m + "/tool/patch",
				m + "/tool/read",
				m + "/tool/write",
			},
			external: true,
		},
		// The opt-in SQLite store registration beside the standard composition.
		{
			path: m + "/server/standard/sqlite",
			allowed: []string{
				m + "/config",
				m + "/config/internal/piimport",
				m + "/config/profile",
				m + "/core",
				m + "/core/decide",
				m + "/core/prompt",
				m + "/core/prompt/agentsmd",
				m + "/ext/cli",
				m + "/ext/compact/handoff",
				m + "/ext/compact/internal/cut",
				m + "/ext/compact/mine",
				m + "/ext/compact/native",
				m + "/ext/compact/pointer",
				m + "/ext/compact/summary",
				m + "/ext/feed",
				m + "/ext/lsp/manifest",
				m + "/ext/lsp/wire",
				m + "/ext/mcp/manifest",
				m + "/ext/mcp/wire",
				m + "/ext/skill",
				m + "/internal/caps",
				m + "/internal/configdir",
				m + "/internal/feedrecord",
				m + "/provider/anthropic",
				m + "/provider/auth",
				m + "/provider/catalog",
				m + "/provider/claudeagent",
				m + "/provider/ollamacloud",
				m + "/provider/codex",
				m + "/provider/embed",
				m + "/provider/internal/anthropic",
				m + "/provider/internal/chat",
				m + "/provider/internal/responses",
				m + "/provider/internal/support",
				m + "/provider/internal/transport",
				m + "/provider/openai",
				m + "/provider/responses",
				m + "/safety/exec",
				m + "/safety/hook",
				m + "/safety/perm",
				m + "/safety/perm/decide",
				m + "/safety/protect",
				m + "/session",
				m + "/session/sqlite",
			},
			external: true,
		},
		// The opt-in remote store registration beside the standard
		// composition: it opens the session/remote client and shares the
		// settings package's closure with its sibling.
		{
			path: m + "/server/standard/remote",
			allowed: []string{
				m + "/config",
				m + "/config/internal/piimport",
				m + "/config/profile",
				m + "/core",
				m + "/core/decide",
				m + "/core/prompt",
				m + "/core/prompt/agentsmd",
				m + "/ext/cli",
				m + "/ext/compact/handoff",
				m + "/ext/compact/internal/cut",
				m + "/ext/compact/mine",
				m + "/ext/compact/native",
				m + "/ext/compact/pointer",
				m + "/ext/compact/summary",
				m + "/ext/feed",
				m + "/ext/lsp/manifest",
				m + "/ext/lsp/wire",
				m + "/ext/mcp/manifest",
				m + "/ext/mcp/wire",
				m + "/ext/skill",
				m + "/internal/caps",
				m + "/internal/configdir",
				m + "/internal/feedrecord",
				m + "/provider/anthropic",
				m + "/provider/auth",
				m + "/provider/catalog",
				m + "/provider/claudeagent",
				m + "/provider/ollamacloud",
				m + "/provider/codex",
				m + "/provider/embed",
				m + "/provider/internal/anthropic",
				m + "/provider/internal/chat",
				m + "/provider/internal/responses",
				m + "/provider/internal/support",
				m + "/provider/internal/transport",
				m + "/provider/openai",
				m + "/provider/responses",
				m + "/safety/exec",
				m + "/safety/hook",
				m + "/safety/perm",
				m + "/safety/perm/decide",
				m + "/safety/protect",
				m + "/session",
				m + "/session/remote",
				m + "/session/remotewire",
			},
			external: true,
		},
		{
			path:     m + "/tool/cliregistry",
			allowed:  []string{m + "/core", m + "/ext/cli", m + "/core/decide", m + "/safety/exec", m + "/internal/caps", m + "/internal/envelope", m + "/internal/jsonutil", m + "/internal/schematext", m + "/internal/tokenize", m + "/core/prompt", m + "/tool/bash"},
			external: true,
		},
		{
			// The tool over the client: it reads the servers a session
			// started and the MCP names the model writes, so it links the
			// client and the settings' own vocabulary, and nothing of the
			// session it is called in.
			path:     m + "/tool/callmcp",
			allowed:  []string{m + "/core", m + "/ext/cli", m + "/internal/caps", m + "/internal/jsonutil", m + "/internal/schematext", m + "/ext/mcp", m + "/core/prompt"},
			external: true,
		},
		{
			path:     m + "/tool/fetch",
			allowed:  []string{m + "/core", m + "/internal/caps", m + "/internal/envelope", m + "/internal/urlnorm", m + "/core/prompt"},
			external: true,
		},
	}
}

// inModule reports whether an import path belongs to the checked module.
func (c Checker) inModule(path string) bool {
	return path == c.ModulePath || strings.HasPrefix(path, c.ModulePath+"/")
}

// Check applies the rules and reports what it finds.
func (c Checker) Check() (Result, error) {
	var res Result
	root, err := filepath.Abs(c.ModuleRoot)
	if err != nil {
		return res, fmt.Errorf("resolving the module root %s: %w", c.ModuleRoot, err)
	}
	c.ModuleRoot = root

	rules := c.rules()
	checked := make([]string, len(rules))
	for i, r := range rules {
		checked[i] = r.path
	}

	for _, r := range rules {
		reason, err := c.skipReason(r.path)
		if err != nil {
			return res, err
		}
		if reason != "" {
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s (%s)", r.path, reason))
			continue
		}
		pkgs, err := c.list(r.path)
		if err != nil {
			return res, err
		}
		res.Findings = append(res.Findings, c.check(r, checked, pkgs)...)
	}

	slices.Sort(res.Findings)
	res.Findings = slices.Compact(res.Findings)
	slices.Sort(res.Skipped)
	return res, nil
}

// check applies r to every package in the closure of r.path. Another checked
// package in the closure is left to its own rule.
func (c Checker) check(r rule, checked []string, pkgs []listPackage) []string {
	byPath := make(map[string]*listPackage, len(pkgs))
	for i := range pkgs {
		byPath[pkgs[i].ImportPath] = &pkgs[i]
	}

	var findings []string
	for _, p := range pkgs {
		if p.Standard {
			continue
		}
		if p.Error != nil {
			// A package whose every file is build-ignored is not seen when
			// it is the rule's own package: the doc promises that a
			// //go:build ignore file does not reach the check. The imports
			// are empty, so there is nothing to scan.
			if p.ImportPath == r.path && len(p.Imports) == 0 && strings.Contains(c.localize(p.Error.Err), "build constraints exclude all Go files") {
				continue
			}
			// A package that does not exist has no directory; it is
			// reported against its importers below.
			if p.Dir == "" {
				continue
			}
			// Its imports are still scanned: an import cycle, which any
			// forbidden import of the core package closes, sets this
			// error and leaves the offending import in Imports.
			findings = append(findings, fmt.Sprintf("cannot check %s: %s", p.ImportPath, c.localize(p.Error.Err)))
		}
		if p.ImportPath != r.path && slices.Contains(checked, p.ImportPath) {
			continue
		}
		for _, imp := range p.Imports {
			target := byPath[imp]
			switch {
			case target == nil || target.Standard:
			case target.Error != nil:
				if target.Dir == "" {
					findings = append(findings, fmt.Sprintf("cannot resolve %s (imported by %s)", imp, p.ImportPath))
				}
			case slices.Contains(r.allowed, imp):
			case r.external && !c.inModule(imp):
			default:
				finding := fmt.Sprintf("%s imports %s", p.ImportPath, imp)
				if p.ImportPath != r.path {
					finding += fmt.Sprintf(" (in the closure of %s)", r.path)
				}
				findings = append(findings, finding)
			}
		}
	}
	return findings
}

// skipReason returns why a package is not checked, or "" when it is.
func (c Checker) skipReason(pkgPath string) (string, error) {
	rel := strings.TrimPrefix(strings.TrimPrefix(pkgPath, c.ModulePath), "/")
	dir := filepath.Join(c.ModuleRoot, filepath.FromSlash(rel))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "does not exist yet", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") &&
			!strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_") {
			return "", nil
		}
	}
	return "no non-test Go files", nil
}

// list runs "go list -e -deps -json" for a package and decodes its stream.
// The child never reaches the network or rewrites go.mod.
func (c Checker) list(pkgPath string) ([]listPackage, error) {
	cmd := exec.Command("go", "list", "-e", "-deps", "-json", pkgPath)
	cmd.Dir = c.ModuleRoot
	cmd.Env = append(os.Environ(), "GOFLAGS="+goflags(os.Getenv("GOFLAGS")), "GOPROXY=off", "GOWORK=off")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go list -e -deps -json %s: %w: %s", pkgPath, err, strings.Join(strings.Fields(stderr.String()), " "))
	}

	dec := json.NewDecoder(&stdout)
	var pkgs []listPackage
	for {
		var p listPackage
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return pkgs, nil
		} else if err != nil {
			return nil, fmt.Errorf("decoding the output of go list for %s: %w", pkgPath, err)
		}
		pkgs = append(pkgs, p)
	}
}

// localize makes the module's absolute paths in a message relative and puts
// the message on one line.
func (c Checker) localize(message string) string {
	message = strings.ReplaceAll(message, c.ModuleRoot+string(filepath.Separator), "")
	return strings.Join(strings.Fields(message), " ")
}

// listPackage is the part of "go list -json" the check reads.
type listPackage struct {
	Dir        string // empty for a package that could not be resolved
	ImportPath string
	Standard   bool
	Imports    []string
	Error      *struct{ Err string }
}

// goflags returns an inherited GOFLAGS value with its -mod flag replaced by
// -mod=readonly, so the check never rewrites go.mod and keeps flags such as
// -tags.
func goflags(inherited string) string {
	var flags []string
	for _, f := range strings.Fields(inherited) {
		if !strings.HasPrefix(f, "-mod=") {
			flags = append(flags, f)
		}
	}
	return strings.Join(append(flags, "-mod=readonly"), " ")
}
