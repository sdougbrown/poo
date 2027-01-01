package standard

import (
	"context"
	"encoding/json"
	"os"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/config/profile/base"
	"github.com/sdougbrown/poo/config/profile/code"
	"github.com/sdougbrown/poo/config/profile/lite"
	"github.com/sdougbrown/poo/config/profile/search"
	syncprofile "github.com/sdougbrown/poo/config/profile/sync"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/ext/codemode/quickjs"
	codemodestarlark "github.com/sdougbrown/poo/ext/codemode/starlark"
	"github.com/sdougbrown/poo/ext/lsp"
	"github.com/sdougbrown/poo/ext/mcp"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/callmcp"
	"github.com/sdougbrown/poo/tool/cliregistry"
	"github.com/sdougbrown/poo/tool/codegraph"
	"github.com/sdougbrown/poo/tool/codemode"
	"github.com/sdougbrown/poo/tool/edit"
	"github.com/sdougbrown/poo/tool/fetch"
	"github.com/sdougbrown/poo/tool/finish"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/history"
	"github.com/sdougbrown/poo/tool/patch"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/tool/write"
)

// addFinishTool gives the session the typed-result tool.
//
// The settings name the schema the result is validated against, and
// the tool is the one the binary links. A session with a schema and no
// tool would never offer the model a way to finish.
//
// The tool joins the profile's tools, so the client is told about it
// like every other tool the session offers.
func addFinishTool(runtime *config.Runtime) error {
	if runtime.FinishSchema == nil {
		return nil
	}
	tool, err := finish.New(runtime.FinishSchema)
	if err != nil {
		return err
	}
	if runtime.Options.Tools == nil {
		runtime.Options.Tools = map[string]core.Tool{}
	}
	runtime.Options.Tools[core.FinishToolName] = tool
	runtime.Options.ToolOrder = append(runtime.Options.ToolOrder, core.FinishToolName)
	runtime.Options.FinishSchema = runtime.FinishSchema
	runtime.Profile.Tools = append(runtime.Profile.Tools, core.ToolInfo{
		Name:  core.FinishToolName,
		Class: core.ClassReadOnly,
	})
	return nil
}

// defaultProfile is the profile a session runs under when neither the
// command line nor the settings name one.
//
// The code profile is the one a coding session runs under: bash is the
// primary tool, and the file tools are the conveniences around it.
const defaultProfile = code.Name

// DefaultProfile returns the profile a session runs under when neither
// the command line nor the settings name one.
func DefaultProfile() string { return defaultProfile }

// linkedProfiles returns the profiles the command links.
//
// The command offers the five profiles the plan names, and no others:
// a profile the command does not link is a profile the command cannot
// run.
func linkedProfiles() []profile.Profile {
	coding, searching := code.Profile(), search.Profile()
	coding.Tools = append(coding.Tools, codegraph.Name)
	searching.Tools = append(searching.Tools, codegraph.Name)
	return []profile.Profile{base.Profile(), searching, syncprofile.Profile(), lite.Profile(), coding}
}

// LinkedProfiles returns the profiles this composition links, for a
// caller that resolves a profile name without building a session.
func LinkedProfiles() []profile.Profile { return linkedProfiles() }

// linkedTools returns the tools the command links.
//
// The tools are built from the settings' options, so the executor and
// the child environment are the ones the settings name. A tool that
// needs nothing from the settings ignores them.
func linkedTools() map[string]config.ToolFactory {
	return map[string]config.ToolFactory{
		"bash": func(opts config.ToolOptions) core.Tool {
			return bash.New(bash.WithExecutor(opts.Executor), bash.WithScrub(opts.Scrub))
		},
		"read": func(opts config.ToolOptions) core.Tool { return read.New(read.WithInputs(opts.Inputs...)) },
		"grep": func(config.ToolOptions) core.Tool { return grep.New() },
		"codegraph": func(opts config.ToolOptions) core.Tool {
			return codegraph.New().WithEmbedder(opts.Embedder).WithLocator(opts.LSP).WithFrozen(opts.CodegraphFrozen)
		},
		"history": func(config.ToolOptions) core.Tool { return history.New() },
		"edit":    func(opts config.ToolOptions) core.Tool { return edit.New() },
		"write":   func(opts config.ToolOptions) core.Tool { return write.New() },
		"patch":   func(config.ToolOptions) core.Tool { return patch.New() },
		"codemode": func(opts config.ToolOptions) core.Tool {
			// An unset engine is the settings' default one, the same
			// value the settings check judges limits by. Starlark is the
			// engine a settings file has to name.
			engine := opts.CodemodeEngine
			if engine == "" {
				engine = config.DefaultCodemodeEngine
			}
			if engine == "starlark" {
				return codemode.New(codemodestarlark.New())
			}
			return codemode.New(quickjs.New())
		},
		"fetch": func(config.ToolOptions) core.Tool {
			return fetch.New()
		},
		"call_cli": func(opts config.ToolOptions) core.Tool {
			return cliregistry.NewCall(opts.Registry).WithSearch(opts.Search).WithSessionTools(opts.ToolNames).WithExecutor(opts.Executor)
		},
		"find_tool": func(opts config.ToolOptions) core.Tool {
			// The search narrows the session's offering, read as it is
			// now: the catalog's entries, and the MCP tools behind
			// call_mcp. Those are already the entries the session can
			// reach, so the search offers nothing the model cannot call.
			return cliregistry.NewFind(opts.Offered)
		},
		config.ToolCallMCP: func(opts config.ToolOptions) core.Tool {
			// The call's own catalog reads the offering once, when the
			// tool is built: the prompt is rendered at the session's
			// start and not again. A construction without an offering
			// — a build's spec probe — lists nothing.
			var offered []cli.Offered
			if opts.Offered != nil {
				offered = opts.Offered()
			}
			return callmcp.New(mcpServers(opts.MCP), offered).
				WithInputs(opts.Inputs...).
				WithSearch(offersTool(opts.ToolNames, cliregistry.FindToolName)).
				WithDeferred(opts.DeferredTools)
		},
	}
}

// mcpSession is the launcher's handle for one session's launch: the group
// that owns the session's server processes, and the names the selection
// declared.
type mcpSession struct {
	// group is the client the launcher started, which owns the processes.
	group *mcp.Group
	// names are the servers the selection declared, in selection order.
	names []string
}

// Servers are the per-server views the tools over them read: the settings'
// interface carries them, so the snapshot and the dispatch read the same
// views, and a handle that lists a tool offers one the call reaches.
func (h *mcpSession) Servers() []config.MCPServer {
	servers := make([]config.MCPServer, 0, len(h.names))
	for _, name := range h.names {
		servers = append(servers, &mcpServer{group: h.group, name: name})
	}
	return servers
}

// Offered returns every entry the servers hold: the package's own derivation
// over the same per-server views the dispatch reads, so a handle is never
// listed without being dispatchable.
func (h *mcpSession) Offered() []cli.Offered {
	return callmcp.Offered(dispatchServers(h.Servers()))
}

// Close stops the servers and waits for their processes to end.
func (h *mcpSession) Close() error { return h.group.Close() }

// Subscribes reports whether the named server advertised resource
// subscriptions, which a declared resource feed needs.
func (h *mcpSession) Subscribes(server string) bool { return h.group.Subscribes(server) }

// ResourceFeed returns the runner of one resource the named server holds.
func (h *mcpSession) ResourceFeed(server, uri string) core.FeedRunner {
	return mcp.ResourceFeed(h.group, server, uri)
}

func (h *mcpSession) ChannelFeed(server string) core.FeedRunner {
	return mcp.ChannelFeed(h.group, server)
}

// mcpServer is one MCP server the launcher started, as the tools over it see
// it: the server's own name, the tools it listed, and a call that qualifies the
// tool with that name.
type mcpServer struct {
	// group is the client the launcher started, which owns the process.
	group *mcp.Group
	// name is the server's declared name.
	name string
}

// mcpServer implements the servers the tools over them read.
var _ callmcp.Server = (*mcpServer)(nil)

// Name is the server's declared name.
func (s *mcpServer) Name() string { return s.name }

// Tools returns the tools the server the group runs now lists — the
// listing of the generation a relaunch installed — and none at all
// while that server is down or failed. The search reads it live, so its
// offering follows the server; the prompt's catalog was rendered at
// attach and does not.
func (s *mcpServer) Tools() []mcp.Tool {
	tools, _ := s.group.Tools(s.name)
	return tools
}

// CallTool calls one of them, qualifying the name the way the model writes it.
func (s *mcpServer) CallTool(ctx context.Context, tool string, args json.RawMessage) (mcp.CallResult, error) {
	return s.group.CallTool(ctx, s.name+"/"+tool, args)
}

// dispatchServers reads the settings' per-server views as the servers the
// dispatch holds: the two interfaces name the same methods, so a view the
// snapshot reads is a server the call reaches.
func dispatchServers(views []config.MCPServer) []callmcp.Server {
	servers := make([]callmcp.Server, 0, len(views))
	for _, view := range views {
		servers = append(servers, view)
	}
	return servers
}

// mcpServers keeps the servers a session started, as the tools over them read
// them.
//
// The settings hold the handles as their launcher returned them, and the
// interface carries the per-server views, so the handles' own answers are the
// servers the call dispatches through — the same views the session's snapshot
// read.
func mcpServers(running []config.MCPRunning) []callmcp.Server {
	var servers []callmcp.Server
	for _, handle := range running {
		servers = append(servers, dispatchServers(handle.Servers())...)
	}
	return servers
}

// offersTool reports whether a session's tool list holds a name.
func offersTool(names []string, name string) bool {
	for _, offered := range names {
		if offered == name {
			return true
		}
	}
	return false
}

// linkedMCPLauncher returns the MCP launcher the command links.
//
// The launcher is the binary's one seam to the MCP client: the
// settings and the profiles hold the declarations and the selection,
// and this is what turns a selected server into a process a session
// owns. It introduces itself with the binary's own version, and it
// resolves a manifest's ${NAME} against the host environment, so an
// explicit reference may reintroduce an ordinary scrubbed variable —
// the operator's choice, and the one the launcher is told the scrub
// rule for. A mandatory denied name never resolves.
//
// linkedLSPLauncher builds the locator a live session resolves
// through. The manifest's ${NAME} resolves against the host
// environment the same way an MCP server's does — an explicit
// reference may reintroduce an ordinary scrubbed variable, the
// operator's choice, and a mandatory denied name never resolves — and
// ${session:id} resolves to the session the locator serves. The locator starts nothing here: a server launches
// on the first codegraph call that needs it, and the session's close
// stops what launched.
func linkedLSPLauncher() config.LSPLauncher {
	hostEnv := exec.Lookup(os.Environ())
	return func(ctx context.Context, launch config.LSPLaunchSelection) (config.LSPLocator, error) {
		locator := lsp.NewLocator(launch.Set, launch.Scrub)
		locator.HostEnv = hostEnv
		return locator, nil
	}
}

func linkedMCPLauncher(version string) config.MCPLauncher {
	hostEnv := exec.Lookup(os.Environ())
	return func(ctx context.Context, launch config.MCPLaunchSelection) (config.MCPRunning, error) {
		group, err := mcp.Launch(ctx, mcp.LaunchOptions{
			SessionID:     launch.SessionID,
			Dir:           launch.WorkingDir,
			HostEnv:       hostEnv,
			Scrub:         launch.Scrub,
			Servers:       launch.Servers,
			ClientVersion: version,
		})
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(launch.Servers))
		for _, server := range launch.Servers {
			names = append(names, server.Name)
		}
		return &mcpSession{group: group, names: names}, nil
	}
}
