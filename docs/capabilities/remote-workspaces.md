---
title: Remote Workspaces
description: Run workspace-dependent tools on a remote poo workspace host with host-owned policy, credentials, containment, and cancellation.
---

# Remote Workspaces

A remote workspace runs a session's workspace-dependent tools on another machine. The host process runs beside the files. `poo workspace host` serves one tree over an authenticated workspace protocol.

The client sends one request per tool call. It is not a distributed filesystem. `read`, `write`, `edit`, `grep`, `patch`, `codegraph`, `bash`, and background jobs all see the same remote tree.

A session can use a local workspace and a remote workspace in one conversation. An unreachable remote workspace fails naming the workspace and never falls back to a local directory.

## Binding a remote workspace

Settings bind a workspace name to a remote host address and credential variable:

```yaml
workspaces:
  enabled: true
  presets:
    dev:
      APP_ENV: development
  remotes:
    build:
      address: unix:///run/poo/build.sock
      credential_env: POO_BUILD_TOKEN
      path: /srv/project
      preset: dev
      description: the build tree
  default: build
```

- **`workspaces.remotes.<name>.address`** (required): host address, such as `unix:///run/poo/build.sock` or `tcp://127.0.0.1:7777`.
- **`workspaces.remotes.<name>.credential_env`** (required): environment variable name holding the bearer credential. Never put the value here.
- **`workspaces.remotes.<name>.path`** (optional): directory below the host root. The host resolves it to the canonical effective root.
- **`workspaces.remotes.<name>.preset`** (optional): Bash environment preset name from `workspaces.presets`.
- **`workspaces.remotes.<name>.description`** (optional): printable one-line description, at most 160 runes.
- **`workspaces.presets`** (optional): map each preset name to Bash environment variables with string values. Use non-secret values only.
- **`workspaces.default`** (optional): workspace name used when a call omits `workspace`. It may name a local saved workspace or a remote binding.
- **`workspaces.enabled`** (optional): enables workspace selection. A non-empty `remotes` map or `default` implies active resolution.

A profile's whole `workspaces` block replaces the top-level block. A remote map key must be a valid workspace name. An optional `name` field must match its map key.

Remote entries are validated explicitly as remote bindings, even when the address is empty. Bad addresses, a missing or malformed `credential_env` name, missing presets, and malformed defaults fail with typed `CodeInvalid` errors. An environment variable named by a valid `credential_env` that is unset or empty fails at dial time, not validation: the client names the workspace.

The session resolves a remote name at call preparation time. Calls carry the binding path and expected effective root. The host revalidates the root and refuses a changed, missing, non-directory, or escaped root.

## Addresses and TLS

An address is `unix:///absolute/path` or `tcp://host:port`. The address parser refuses userinfo, query strings, fragments, relative paths, and control characters.

Plaintext is allowed on any address, including non-loopback addresses. TLS is configuration, not enforcement. Poo does not refuse a plaintext address; an optional TLS layer may be added later.

Bearer authentication is mandatory on every request. A missing, wrong, or wrong-length credential is refused before any tool runs. The refusal reveals nothing about the host.

`unix://` is the recommended transport for a host on the same machine. The host refuses an existing Unix socket path and leaves foreign entries alone. On shutdown it removes only the socket it created.

## Credentials

A binding stores only the credential variable's name, never its value. The client reads the variable at dial time. The host reads its own variable at startup.

The host refuses to start when its variable is unset, empty, or unusable in an Authorization header. Unusable means whitespace or control characters, including Unicode ones; the host never trims a secret. The error names the variable and never prints a value. The client fails its dial naming the workspace.

The credential travels only in the `Authorization` header. It never appears in a URL, path, request body, settings file, CLI flag, argv, startup line, help, transcript, event, notice, or error.

The client scrubs every bound credential variable name from session and child environments. This covers top-level and profile bindings, including inactive profiles. Presets, `tools.env.set`, editor defaults, and `tools.env.passthrough` cannot rebind a reserved name.

Launcher templates cannot resolve a workspace credential name. CLI entries, feeds, and MCP server environment bindings refuse a reserved name. MCP and LSP command, argument, and environment templates refuse one too.

The host independently removes its own credential variable name from every Bash child environment. It never passes its environment to a child. A request environment is normalized and treated as the whole child environment.

## Default workspace and local context

`workspaces.default` can name a remote binding. Every workspace-dependent call then resolves that remote workspace when it omits `workspace`.

A default-only block activates resolution instead of falling back to local execution. The `workspaces` tool cannot save or remove a settings-bound name. Settings-bound names stay owned by settings and profiles.

The session's opening working directory stays local. Local project instructions, skills, and focus still load from it. The host's `AGENTS.md` and skills are not fetched (non-goal).

An explicit local workspace overrides a remote default for that call on tools that accept a local workspace. `patch` accepts only a remote workspace selection.

## Starting a host

Run one host beside the files:

```bash
export POO_BUILD_TOKEN="$(cat /run/secrets/poo-build-token)"
poo workspace host \
  --listen unix:///run/poo/build.sock \
  --credential-env POO_BUILD_TOKEN \
  --root /srv/project \
  --settings /etc/poo/host-policy.yaml
```

| Flag | Required | Meaning |
|---|---|---|
| `--listen ADDRESS` | yes | `unix:///absolute/path` or `tcp://host:port` address to bind. |
| `--credential-env ENV` | yes | Environment variable name holding the bearer credential. Never its value, and the value cannot carry whitespace or control characters, including Unicode ones. |
| `--root DIR` | no | Workspace root directory. Defaults to the process working directory. |
| `--settings FILE` | yes | Path to the dedicated host-policy file described below. |

The command has no credential value flag. It refuses unknown flags such as `--credential` or `--token`. It reads no session settings, profile, defaults, discovery, or environment policy overlay.

`--settings` is the only shared flag accepted, and every other shared flag is refused. It names only the dedicated host-policy file. The host reads it once and validates it before listening. It constructs no model or session runtime.

On startup the host prints one line naming only the listen address and root. A failure after the listener exists closes the host and removes its socket. A refusal exits non-zero without echoing a credential value. The host resolves `--root` and `--settings` by OS path rules, and refuses a resolved root with control characters.

`SIGINT` and `SIGTERM` close the host. The host stops admission, cancels active calls, drains teardown, and removes the Unix socket it created.

## Host policy file

The host-policy file accepts exactly two top-level keys:

```yaml
protected_paths:
  - "~/.ssh/**"
  - "/srv/project/**/.env"
restrict:
  read: true
  grep: true
  edit: true
  write: false
  patch: true
```

| Key | Type | Meaning |
|---|---|---|
| `protected_paths` | array of strings | Protected-path globs using `protect.Compile` syntax. Paths are absolute or start with `~`. |
| `restrict` | object | Boolean keys only: `read`, `grep`, `edit`, `write`, and `patch`. |

A `restrict` key set to `true` confines that tool to the host's effective root. Omitted keys default to `false`.

The file has no `tools.` wrapper and no other keys. Session, model, server, profile, and workspace sections are all refused. The extension must be `.yaml`, `.yml`, `.json`, or `.toml`. The three formats hold the same schema.

Decoding accepts exactly one complete document. Duplicate keys, extra YAML documents, YAML merge keys, unsupported tags, unknown keys, wrong types, and null values are refused. Schema errors can identify a field or index, such as `protected_paths[0]` or `restrict.read`; not every refusal does (a duplicate YAML key or an invalid glob may name only the key or section).

At least one protection is required. A non-empty `protected_paths` entry or a true `restrict` entry satisfies it. An empty or all-false policy refuses to start.

## Host-owned enforcement

The host owns its policy and never lets a request weaken it. Request policy is additive and tightening only. Protected globs are unioned, restrictions are ORed, and request `ReadRoots` never grant access.

The host confines direct file-tool path arguments to the selected workspace boundary independently. It refuses `../` and absolute paths outside the root, resolves symlinks, and refuses symlink escapes into protected or outside paths. A `read`, `write`, `edit`, `patch`, `codegraph`, or `grep` path argument that targets a protected or restricted path is refused before the tool runs; the refusal is model-visible and has no file effect.

The same policy covers `read`, `write`, `edit`, `grep`, `patch`, and `codegraph`. Every patch target and every file visited by a search is checked. A partial patch with one forbidden target writes nothing.

A search whose start path is allowed still walks its tree. Files that match a protected glob are skipped rather than failing the search: the public matches are returned and the result reports the skipped count (`N protected files skipped`). Excluded content never appears in the result.

`bash` takes no path argument the host confines to the root. Each host `bash` call runs in the sandbox below, which mounts the system paths read-only, binds the workspace directory read-write, and masks protected paths. Shell arguments outside the root are not refused one by one; the sandbox's mounts, masks, and namespace bound the command.

Client-side tool preparation is advisory for summaries, asks, and hooks. The host runs its own authoritative preparation and call. A client-side check alone is not the boundary.

## Containment and fail-closed startup

Every host `bash` call and service runs under containment. On Linux that is the existing bubblewrap executor. Its PID namespace owns the whole process tree, including descendants that leave the process group or session.

The host checks containment support at startup. Where it cannot guarantee whole-tree teardown, startup fails closed with a containment error. The host never falls back to the weaker local executor.

Native macOS and Windows containment backends are deferred. A host on those platforms refuses to start until an equivalent containment backend is linked. The containment contract sits behind `exec.Executor`, so another backend can plug in without a redesign.

The sandbox network is shared with the host by default, matching bwrap's default. The host's protected paths are also masked inside the sandbox.

## Cancellation, background jobs, and services

Cancelling a remote foreground `bash` call sends a cancel to the host and stops its process tree. Cancellation covers child, grandchild, and separate-session descendants. The host checks for cancellation before tool preparation and before tool entry. A cancelled tool returns its error with any partial output it produced. Those checks are not atomic with tool entry, so a cancel landing after the last check races the tool start. The client drains the in-flight response for a bounded grace period after sending cancel. Output that has not arrived when that bound expires is dropped.

Losing the client connection cancels the in-flight call on the host. Host shutdown does the same and waits for process teardown. Cancellation checks precede tool entry but are not atomic with it.

Remote background jobs work with `background: true` or a recognized background shorthand. A foreground remote call is not promoted automatically. A job requires an explicit background request.

Cancel a remote job with `jobs` action `cancel`, or wait for its timeout. Cancellation and timeout stop the remote process tree. The job ends cancelled or timed out, keeping output produced before teardown. The client's response drain is bounded, so output still in flight at the deadline is not delivered.

An ordinary remote job arms the ordinary job timeout. A remote service keeps no job timeout. Remote jobs and services stay visible after the initiating turn ends.

Remote jobs and services count as running jobs until terminal teardown. Hibernation is not implemented in this stack; only the running-job accounting is present.

### Service jobs and detach

Detachment is an executor capability, not a fixed remote rule. The strict bubblewrap executor reports no detach capability. Recognized detach requests then fail with this exact message:

```
detach isn't supported by this workspace's executor
```

This covers the recognized `setsid` shorthand and explicit `jobs detach`. A `nohup CMD &` command starts a managed service instead, not a detach request. The service stays tracked and stops at session close. A cleverer launch still runs, then dies with the sandbox at teardown. No remote detach state or detach receipt exists.

Core excludes remote calls from background promotion and detach state, so an executor capability alone would not enable them.

## Local and remote workspaces in one session

Pass `"workspace"` to `read`, `grep`, `edit`, `write`, `patch`, `bash`, or `codegraph` to select a workspace per call. Omitting the name uses the session default. `patch` accepts only a remote workspace selection; the other tools accept local or remote workspaces.

Two workspaces with the same path spelling keep distinct identities. Duplicate detection qualifies remote calls by workspace name. Local duplicate keys stay unchanged.

Permission asks and hooks see the resolved effective working directory. Their metadata carries only the sanitized workspace name, path, preset, and description. It never carries a host address or credential variable name.

The `workspaces` tool lists and inspects remote bindings beside local names. Its list shows name, default marker, preset, description, and a safe location. Saving or removing a settings-bound remote name is refused.

## Unsupported workspace surfaces

Workspace-dependent tools route through the remote seam when a remote workspace is selected. Other surfaces depend on the local working directory and refuse before their local runner runs.

These surfaces refuse when a remote workspace is selected by default:

- `call_cli` and direct CLI registry entry tools.
- `call_mcp` servers.
- Ad-hoc command feeds.
- Workspace-dependent command and file feed subscriptions.
- Hook command probes associated with a remote invocation.
- Relative feed images and working-directory fault logs.

The refusal names the tool and the workspace. It happens before any local process, server, or file effect. A nested call and a read-only tool probe inherit the selection, so neither bypasses it. Read-only tool probes route to the remote workspace instead.

Management, network-only, and support tools stay available. These include `workspaces`, `scripts`, `jobs`, `history`, `finish`, `find_tool`, `fetch`, and `codemode` orchestration. `codemode` nested effects still route or refuse per call.

`feeds` management actions and non-workspace feeds stay available. A workspace-dependent subscription and an ad-hoc command feed refuse. On a tool that accepts a local workspace, explicitly naming one overrides the remote default for that call.

### Tree-only codegraph

Remote `codegraph` runs on the host tree. The client never launches a local language server for a remote call. The host launches no language server either; the call is tree-only.

An unsupported source file returns a clear refusal. Use `read` or `grep` for that file instead. This is a deliberate non-goal, not a silent local fallback.

## Unreachable workspaces and no fallback

An unreachable host fails the call naming the workspace and the cause. An authentication failure names the workspace and never prints the credential. A refused handshake starts no tool.

The client never consults a local directory for an unreachable remote workspace. A default remote workspace that is unreachable fails calls that resolve to that workspace. A call naming another workspace resolves on its own. A failed dial is forgotten, so a later explicit call can retry after the host returns.

A binary without a linked remote workspace client refuses a remote binding at build time. The error is a configuration error naming the workspace. Non-workspace operations keep working beside the failed remote selection.

## Non-goals

- Provisioning hosts, including SSH placement and host lifecycle, stays outside poo.
- Snapshotting, syncing, or migrating a workspace between hosts is not provided.
- Coordinating several concurrent writers on one remote tree is not provided.
- Language-server integration against remote workspaces is not provided; codegraph is tree-only.
- Fetching remote `AGENTS.md` files or skills is not provided.
- Native macOS and Windows host containment backends are deferred to a later investigation.
- Detached processes on the host and automatic remote promotion are excluded.

## Rollback notes

To stop using remote workspaces, remove the binding or stop the host. Never remove host enforcement or cancellation beneath a still-runnable host.

A rollback must not ship a host that listens without protected-path and restriction enforcement. It must not ship a host that cannot cancel and tear down a remote process tree.

If enforcement or cancellation support is removed, stop every matching host first. A host that remains runnable without those guarantees is an unsafe configuration. Restart hosts only with a build that restores both guarantees.

Plaintext transport is not a rollback blocker; it is allowed policy. Every route still requires a valid credential. Removing an optional TLS layer never removes bearer authentication.

## Related

- [Built-in Tools & Jobs](/capabilities/tools-and-jobs#workspaces) for workspace management and job behavior.
- [Permissions & Safety](/operations/permissions-and-safety) for protected paths and child environment filtering.
- [Sandboxing (bwrap)](/operations/sandbox) for the host containment executor.
- [Settings Reference](/reference/settings#workspaces) and [CLI Reference](/reference/cli#poo-workspace-host).
