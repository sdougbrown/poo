---
title: Language Servers
description: Configure lsp.json manifests so codegraph resolves symbols through a real language server, with the tree walk standing in for what no server claims.
---

# Language Servers

`poo` can run [LSP](https://microsoft.github.io/language-server-protocol/) language servers as session-owned stdio child processes and answer `codegraph`'s symbol questions through them. An `lsp.json` manifest **declares** which servers exist. The first `codegraph` call that requires a server starts it; the server stops itself after an idle spell.

The model never names a server. The `codegraph` tool keeps its name-addressed contract (`defs`, `refs`, `callers`), and the header says which tier answered.

## Profile opt-in (`lsp_servers`)

Loading a manifest starts nothing and resolves nothing. A session resolves through only the servers its profile's `lsp_servers` list names, the way MCP servers start only the ones `mcp_servers` names:

```yaml
profiles:
  coder:
    base: code
    lsp_servers: [pyright]
profile: coder
```

The selection adds server names to the base profile's list, deduplicated in order of first appearance. Selecting a server name that no loaded manifest defines produces a warning and skips it. A session whose profile names no server keeps codegraph entirely on its own parsers, whatever the manifests declare.

## Resolution tiers

`codegraph` answers each verb from the first tier that claims the file:

1. **Go parser** — `go/ast`, always, for `.go` files.
2. **Language server** — when an `lsp.json` server claims the extension, the tool resolves the symbol through the server. `workspace/symbol` locates the definition. `textDocument/references` or the call hierarchy then answers the verb. The header reports `lsp-resolved`. Each row names its server (`(lsp pyright)`).
3. **Tree-sitter name walk** — the candidates for everything else.

A server's rows stand in for the candidates: the walk skips the extensions a configured server claims. One tier answers per verb, and the two never double-report a file. A server that fails to start or answer adds a note to the header (`lsp: <server>: <reason>`); the walk answers beside it.

## Loading `lsp.json` manifests

`poo` reads manifests from:

1. **Default user directory**: `$XDG_CONFIG_HOME/poo/lsp/` (typically `~/.config/poo/lsp/`), loaded when `lsp.defaults` is absent or `true`. A missing directory is not an error.
2. **Configured paths**: `lsp.paths` in settings (files or directories). The `POO_LSP_PATH` environment variable adds more, OS path-list separated, as do the repeatable `--lsp-path` flags on `poo run`, `poo serve`, and `poo prompt`.

Directories contribute their `.json` files and skip non-`.json` files. Relative paths resolve against the working directory; `~/` resolves under the home directory.

```yaml
lsp:
  paths:
    - lsp.json
  defaults: false   # ignore ~/.config/poo/lsp/
```

### Manifest rules

- Top-level `servers` is required and must not be empty. Each key is the server name: letters, digits, `-`, and `_`.
- Each entry reads `command` (required), `args`, and `extensions` (required, at least one). Every other key fails the load. The file is poo's own shape, so an unknown field is a typo to name, not a field to skip.
- Two servers claiming one extension fail the load. The same goes for a server name defined in two files: a file has to mean one server.

```json
{
  "servers": {
    "pyright": {
      "command": "pyright-langserver",
      "args": ["--stdio"],
      "extensions": [".py", ".pyi"]
    },
    "rust-analyzer": {
      "command": "rust-analyzer",
      "extensions": [".rs"]
    }
  }
}
```

## Launch template variables

`command` and each element of `args` support template expansion, resolved **at server launch** (not when the manifest loads), with the template grammar the MCP manifests also parse:

| Syntax | Resolution |
|---|---|
| `${NAME}` | Host environment variable `NAME`. Missing variable fails the launch, naming the server and variable. |
| `${NAME:-default}` | Host environment variable `NAME`, or `default` if unset. |
| `${session:id}` | The session's own ID (stable across session resume). Cannot take a default. |
| `$$` | Literal `$`. |

```json
{
  "servers": {
    "pyright": {
      "command": "pyright-langserver",
      "args": ["--stdio", "--cancellationReceive", "${session:id}"],
      "extensions": [".py"]
    }
  }
}
```

## Process lifecycle and trust

- **Session-owned**: The servers a profile selects attach to the session the way the MCP servers do. They run for the session that started them, and they stop when the session ends. A build starts no server; a session with no `codegraph` call starts none.
- **Lazily launched within the session**: A server's process starts on the first `codegraph` call that needs it, in the session's working directory. The locator exists from the session's construction; the process starts with the call.
- **Unsandboxed host process**: Servers start directly on the host, not through the session's executor or sandbox, and run as the user running `poo`. They inherit the host environment minus `tools.env.scrub`. Select a server with the same trust boundary as installing a program.
- **One workspace root**: A server answers for the directory the session works in. If a session moves to a different working directory, the locator restarts its servers at the new root.

## What the model sees

The `codegraph` tool answers its name-addressed verbs (`defs`, `refs`, `callers`) through the resolution ladder. A `defs` on one file's path, with no symbol, lists that file's declarations through the server claiming its extension, falling back to the walk's own declaration list when none claims it. The `semantic` verb resolves through the embed role, never through a server.

- Rows resolved through a server carry `(lsp <server>)`, the way a name-based row carries its own evidence. Their kinds are the protocol's own: `function`, `method`, `class`, and the rest.
- The header reports `lsp-resolved` when the answer carries rows a server resolved, and `lsp: <name>: <reason>` when one failed. A server that answers with nothing it resolves leaves the walk's own rows standing, and the header says nothing of lsp.

## Binary capability

The seam is the MCP launcher's. A profile that selects a server on a binary that links no lsp client fails the build. A session of that build cannot start what its profile selected. A selection the settings cannot back — a profile naming a server no manifest declares — warns per selected server, the way the MCP build does. A profile that names no server keeps codegraph entirely on its own parsers, whatever the binary links. A binary that links both reads the manifests the settings load, and a session resolves through only the servers its profile selects.

## Limitations

- **`refs` and `callers` need a definition anchor.** The tool resolves the symbol's declaration sites first, with `workspace/symbol`. The verb's query then fans out from each one. A symbol the server cannot locate yields no server rows.
- **Rows outside the walked tree are dropped.** A reference to a symbol in another repository's checkout does not appear. The tool reports the tree it walked.
- **The `semantic` verb stays embed-only.** Language servers never answer it; it still resolves through the embed role.

## See also

- [Built-in Tools & Jobs](/capabilities/tools-and-jobs) — the `codegraph` tool's verbs and row shapes.
- [MCP Servers](/capabilities/mcp-servers) — the other manifest-declared child process a session runs.
- [Manifests Reference](/reference/manifests) — the paths every manifest family loads from.
