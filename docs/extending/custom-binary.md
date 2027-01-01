---
title: Build Your Own Binary
description: Compose a custom poo binary with server.New, wire.Serve, wire.Factory, profiles, executors, and a compile-time closure gate.
---

# Build Your Own Binary

Poo is a library first. A consumer composes only the packages it wants into its own binary—selecting the tools, executors, profiles, and providers it links. Anything the binary omits is not reachable at runtime because it is not compiled into the executable.

`cmd/poo` is one such composition. `wire/conformance/testdata/readonly` is the smallest: it serves the `search` profile, `read`, `grep`, `history`, and the OpenAI transport, with no shell and no tool capable of mutating state.

## Use the standard composition

Import `github.com/sdougbrown/poo/server/standard` to use the same composition as `poo serve`.
Pass loaded settings, overrides, the working directory, and your build identity to `standard.Options`.

```go
build := core.BuildInfo{Name: "my-poo", Version: version}
srv, err := server.New(standard.Options(settings, overrides, dir, build))
```

The options include the built-in profiles, tools, and executors.
They also include the launchers for language servers and [MCP servers](/capabilities/mcp-servers), and the default path for user instructions.
The server adds `finish` when the settings provide a result schema.
Your binary still chooses the transport, authentication, and wire extensions.

If your settings select the SQLite store, add a blank import of `github.com/sdougbrown/poo/server/standard/sqlite`.
That import registers the backend without opening a database or changing the configured store.
A binary that links neither package can still use `server.New` with its own composition.

The standard composition wires `WorkspaceDialer` to `remote.NewDialer().Dial`; a binary that omits it refuses remote workspace bindings at build time. See [Remote Workspaces](/capabilities/remote-workspaces).

## Wiring `server.New` and `wire.Serve`

`server.New` takes loaded settings, linked tools, executors, and profiles, and returns a `*server.Server` that implements `wire.Factory`. Pass it to `wire.Serve` to expose the JSON-RPC 2.0 protocol over stdio:

```go
settings, err := config.Load(*settingsPath)
if err != nil {
	return err
}
srv, err := server.New(server.Options{
	Settings:       settings,
	WorkingDir:     dir,
	DefaultProfile: search.Name,
	Tools: map[string]config.ToolFactory{
		"read":    func(config.ToolOptions) core.Tool { return read.New() },
		"grep":    func(config.ToolOptions) core.Tool { return grep.New() },
		"history": func(config.ToolOptions) core.Tool { return history.New() },
	},
	Profiles: []profile.Profile{search.Profile()},
	Build:    core.BuildInfo{Name: "poo-readonly", Version: version},
})
if err != nil {
	return err
}
return wire.Serve(wire.Options{
	In:      os.Stdin,
	Out:     os.Stdout,
	Factory: srv,
	Build: protocol.Build{
		Name:       "poo-readonly",
		Version:    version,
		PooVersion: version,
	},
})
```

## Serving several connections: `wire.NewHub`

`wire.Serve` serves one connection, and by default the connection owns
the sessions it opens: they close when the stream ends, which is `poo
serve`'s contract. A binary that serves several connections — a daemon
with one process and many front doors — builds one hub and passes it in
every `Options.Hub`:

```go
hub := wire.NewHub()
defer func() {
	_ = hub.Close()
	if err := hub.Wait(context.Background()); err != nil {
		log.Printf("closing sessions: %v", err)
	}
}()
for _, conn := range conns {
	go func(c net.Conn) {
		_ = wire.Serve(wire.Options{
			In:      c,
			Out:     c,
			Factory: srv,
			Build:   protocol.Build{Name: "poo-multi", Version: version},
			Hub:     hub,
		})
	}(conn)
}
```

The sessions the connections open live in the hub: a dropped connection
ends only its attachment, and the client reattaches with
`session/attach` naming the last sequence number it holds. The
handshakes announce `capabilities.attach`, so a client knows the surface
is there. At shutdown, call `Hub.Close()` to stop admission and start
teardown. It returns `core.ErrCloseInProgress` until the final result is
ready. Then call `Hub.Wait(ctx)` and check its result before checkpointing
stores or treating shutdown as clean. It waits for sessions the hub still
held when shutdown started, including ones already closing. It returns
the joined errors from session teardown and store release. Cancelling
`ctx` stops the wait, not teardown.

Call `Close`, but not `Wait`, from a teardown callback. Waiting there can
block the callback that shutdown needs to finish. For a session you own
directly, `core.Session.Close()` still performs teardown synchronously if
it starts the close. If it returns `core.ErrCloseInProgress`, call
`core.Session.WaitClosed(ctx)` from outside the callback before releasing
the store.

The hub performs no per-session authorization: every connection served
with the same `Hub` may attach to, replay, and answer the asks of every
session it holds. A daemon whose transport is reachable beyond a single
user confines its connections to one trust boundary in the transport
itself.

`session/load` of a session the hub already holds attaches the loading
connection to the opening that exists: the core session is built once
per opening, and its store lease is held for the opening's life. A
permission ask reaches every attachment that negotiated
`permission_answers`; the first answer wins, and the others are told
with a `permission/resolved` notification.

### Serving WebSocket clients

Link `github.com/sdougbrown/poo/wire/websocket` to expose the
[wire protocol](/extending/wire-protocol#websocket-authentication) on an HTTP/1.1 endpoint.
The handler takes the same factory, build, limits, and shared hub as `wire.Serve`.

```go
wireHandler, err := websocket.New(shutdownContext, websocket.Options{
	Wire:          wire.Options{Factory: srv, Hub: hub},
	Authenticator: checkCredentials,
	AllowInBand:   true,
})
if err != nil {
	return err
}
mux.Handle("/wire", wireHandler)
```

`checkCredentials` verifies the requested scheme and its JSON credentials with a deadline.
For example, check the `token` scheme against a deployment secret using a constant-time comparison.

Set `RequestAuthenticator` instead of `Authenticator` if the server identifies clients from the connection.
For example, `peerIsOwner(r)` can check the identity in a verified TLS client certificate:

```go
opts := websocket.Options{
	Wire: wire.Options{Factory: srv, Hub: hub},
	RequestAuthenticator: func(ctx context.Context, r *http.Request) bool {
		return peerIsOwner(r)
	},
}
```

The hook runs before the upgrade. The handler removes the `Authorization` header from the copy it passes to the hook.
The hook must honor cancellation and handle concurrent calls. Leave `AllowInBand` off.

All admitted clients get the same wire access. Do not share an endpoint or hub across trust boundaries.
Browser origins must match the request host unless the deployment configures `OriginPatterns`.

Mount the handler behind a TLS-terminating proxy or set `http.Server.TLSConfig` and serve TLS directly.
Set `ReadHeaderTimeout` and enforce connection and request-rate limits at the listener or proxy.
Cancel `shutdownContext` during shutdown because `http.Server.Shutdown` leaves upgraded sockets open.
Close the hub when the process ends.

An authenticated socket receives pings every 15 seconds by default.
If no matching pong arrives by the next interval, the handler disconnects the client.
`IdleTimeout` sets the full interval budget. `ReadLimit` caps incoming messages at 16 MiB by default.
Authentication defaults to a five-second deadline. The in-band authentication message cannot exceed 16 KiB.
`wire.Bounds` still controls output queues and write stalls.

### `wire.Factory`

`wire.Factory` is the seam between the wire transport (`poo/wire`) and your binary's runtime configuration. The wire server never reads settings or constructs sessions directly; it delegates to the factory:

- `Profiles()`, `DefaultProfile()`, `Capabilities()`, `Roles()`: reported during the `poo/initialize` handshake.
- `Create(...)` and `Load(...)`: construct or resume a `*core.Session` for a client request, receiving a `wire.FactoryEnv` with the server's `Observer` and permission `Client`.
- `Configure(...)`: applies between-run session updates (model, reasoning, prompt variant, etc.).
- `Models(...)` and `Settings(...)`: serve `models/list` and `settings/get`.

`server.New` implements `wire.Factory` on top of `config.Build`, caching runtimes per profile/model combination while keeping each session's store, prompt overrides, and permission asks isolated.

### `wire.Extension`

`wire.Options.Extension` extends the protocol without forking `wire`. Your binary serves methods of its own, announces capability keys, adds optional result fields, and sends notifications and events.

```go
type extension struct{}

func (extension) Methods() []string { return []string{"acme/plan"} }

func (extension) Capabilities() map[string]any { return map[string]any{"acme": true} }

func (extension) Dispatch(method string, params json.RawMessage, notify wire.Notifier) (any, *protocol.Error) {
	var in struct{ Name string `json:"name"` }
	if err := protocol.DecodeParams(params, &in); err != nil {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, protocol.DataInvalidParams, "%s", err.Error())
	}
	if err := notify.Notify("acme/planned", map[string]any{"name": in.Name}); err != nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError, "%s", err.Error())
	}
	return map[string]any{"plan": in.Name}, nil
}
```

The server calls `Dispatch` off the reader goroutine, the way it calls a built-in method, and answers with what it returns. Decode params with `protocol.DecodeParams` to get the built-in methods' strict decoding. A method the extension does not name is answered `method_not_found`. The server reads `Methods` once, when it starts. `wire.Serve` refuses an extension that names a method the protocol serves or sends. It also refuses a nil extension value, and a capability key the contract already has makes the handshake fail to encode rather than shadow it. An extension therefore never shadows the protocol.

Two optional interfaces add the rest of the seam:

- **`wire.ResultFields`**: `ResultFields(method)` returns fields spread into that method's result object. A field belongs under a capability your extension announces, so a client that does not know it ignores it. A field whose key the result already holds is refused, and the request answers `internal_error`.
- **`wire.SessionCloser`**: `SessionClosed(sessionID, notify)` runs once per session close, after the session's own events and before its waiters are released. Use `notify.NotifyEvent` to send one last event; the close queues it but does not wait for the client to read it.

`wire.Notifier.Notify` sends a notification of your own method. The protocol's own methods are refused, so an event always goes through `NotifyEvent`. `NotifyEvent` records an event in a session's log and sends it as the `event` notification. The wire numbers the event itself, so the log stays unique and increasing beside the core's events: a sequence the wire has already passed is replaced by the next one, and a sequence above the next one is refused. The notification carries the number the log holds. An unknown session and an event type the wire reads for a run's outcome are refused, so an extension cannot settle a run. Both sends report a full output queue as an error: the client stopped reading, and the transport fails.

A nil extension keeps today's traffic exactly.

## The client package

A binary embeds the server side; its clients need the client side, and the [`client` package](/extending/client-contract) is the one connection every Go client talks through: it demuxes answers, events, permission asks and live-state hints over the same pipes, and its option turns the live-state contract on. The intent table and keymap the view surface evaluates are data files that package embeds, and [their contract](/extending/client-contract) is what a client in another language ports.

## Profiles, executors, and session options

### Profiles and tools

`server.Options.Profiles` lists the profiles the binary offers, and `server.Options.Tools` maps tool names to `config.ToolFactory` constructors. Each map key must match the name returned by the tool's `Spec()`. A profile, permission rule, or manifest that references an unlinked tool fails validation with a typed error.

Use `server.Options.SessionTools` to mutate each runtime the factory builds before creating a session. For example, it can add `finish` for structured output when settings opt into a schema no profile lists.

### Executors

Register only the command executors your binary links using `exec.NewRegistry`:

```go
registry := exec.NewRegistry()
registry.Register("local", func(exec.Options) (exec.Executor, error) {
	return bash.NewLocal(), nil
})
```

Pass `registry` in `server.Options.Executors`. An executor is resolved only when a profile offers `bash`, runs a model feed, or runs a CLI registry command. A read-only binary passes `nil` and cannot spawn commands. If settings request an executor name that is not registered, `config.Build` returns `exec.ErrUnknownExecutor` rather than falling back to another executor.

A view feed ([`kind: state`, `target: view`](/capabilities/feeds-and-daemon#state-feeds-for-the-view-kind-state-target-view)) makes the executor optional at build time: `config.Build` resolves one when the loaded manifests declare command feeds and the registry links the feed executor, and records the missing-executor reason when it does not. An opening that does not negotiate `live_state` runs none of them. A binary with only user view feeds therefore needs no executor to build or open a session. `ViewFeedsOption` never builds an executor at opening: it uses the executor the build resolved, or — when the build recorded none — adds the view feeds pre-faulted. The opening still succeeds, and each view feed row shows `faulted` with `last_error` naming the missing executor.

### Overrides and manifest paths

`server.Options.Overrides` carries CLI flag overrides (such as `FeedsPaths`, `CLIRegistryPaths`, and `MCPPaths`). `server.New` automatically merges environment overrides (`POO_FEEDS_PATH`, `POO_CLI_REGISTRY_PATH`, `POO_MCP_PATH`, `POO_SKILLS_PATH`) via `config.EnvOverrides`. A binary that calls `config.Build` directly must call `config.EnvOverrides` itself if it wants environment path support.

For manifest-driven capabilities that do not require linking custom Go tools, see:

- [CLI Registry & Script Tools](/capabilities/cli-registry)
- [Feeds & Daemon](/capabilities/feeds-and-daemon)
- [MCP Servers](/capabilities/mcp-servers)
- [Manifests Reference](/reference/manifests)

### Recovering from repetitive reasoning

Set `core.Options.RecoverRepetition` to supply a recovery instruction from your Go binary.
With `server.New`, set `runtime.Options.RecoverRepetition` in `server.Options.SessionTools`.
Leave the hook unset to keep the default streaming behavior.

Poo detects exact repeated passages across reasoning chunks before the response emits any answer text or tool calls.
It closes that response and passes the run ID and turn number to the hook, without passing the reasoning text.
Return a system instruction for the next turn, or an empty string to decline recovery.
The hook uses the session's hook timeout. An interrupt discards its decision.
A hook that misses its deadline settles the run as `hook_error`.

Poo preserves prior tool results and does not replay the interrupted reasoning.
The instruction applies only to the recovery turn and does not replace the session's system prompt.
If the hook declines or repetition recurs, the run settles `invalid_turns` with detail source `repetitive_output`.

### Permission askers

`permission.askers` distinguishes between an absent list and an explicit empty list:

- **Absent**: uses the binary's default chain (`[wire]` in `server.New` / `poo serve`).
- **Explicit empty list (`[]`)**: configures a chain with no askers, so any `ask` decision goes straight to the configured fallback.

A chain may name an asker the runtime cannot provide, such as `wire` in headless `poo run`. That asker is dropped with a schema-backed warning (`fairWhen` on `has_wire_client`) instead of failing the settings file.

Over the wire, the `wire` asker only sends `permission/ask` requests to a client that declared `capabilities.permission_answers: true` in `poo/initialize`. Otherwise every ask falls back and `session/create` / `session/load` include a warning explaining the missing capability.

## Inspecting linked packages

Check which tool packages a binary actually links with `go list`:

```sh
go list -deps ./cmd/my-poo | grep 'poo/tool'
```

## The closure gate

The main security and footprint guarantee of composing your own binary is what it does *not* link. Enforce this in CI with a closure test that inspects `go list -deps`:

```go
deps := listDeps(t, "./wire/conformance/testdata/readonly")
for _, excluded := range []string{
	"tool/bash",
	"tool/edit",
	"tool/cliregistry",
	"tool/codemode",
	"tool/fetch",
	"ext/codemode/starlark",
	"ext/codemode/quickjs",
	"safety/exec/bwrap",
	"ext/mcp",
	"tool/callmcp",
} {
	if slices.Contains(deps, modulePath+"/"+excluded) {
		t.Errorf("the read-only binary links %s", excluded)
	}
}
```

`internal/depcheck/closure_test.go` implements this gate for the reference read-only binary. Always assert both **exclusions** (forbidden packages and third-party SDKs are absent) and **inclusions** (intended packages are present). Otherwise, a broken target that imports nothing could vacuously pass the exclusion check.
