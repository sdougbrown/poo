# Delegate to Avenor from poo

Avenor owns the delegate surface. Its `manifest` command prints the feed and CLI-registry manifests a poo session loads, so this example keeps no copy of them. The inbox can wake an idle session, and you do not need an MCP (Model Context Protocol) client.

## Set up

1. Put `avenor` on `PATH`, version 0.54.1 or later. That build has `avenor manifest` and `avenor_peers`, and the entries match the binary that prints them.
2. Add both commands to your poo settings:

   ```yaml
   feeds:
     commands:
       - [avenor, manifest, feed, --bind-host=poo]

   cli_registry:
     commands:
       - [avenor, manifest, cli-registry, --bind-host=poo, --delegation]
   ```

   Append them to any lists you already have. Each command runs when the session is built. If a command exits non-zero or its manifest does not load, the build fails and names that command.

   A settings file or profile that sets `feeds.defaults: false` and `cli_registry.defaults: false` runs without ambient user manifests.
3. Run `poo` with a profile that offers the registered tools: a profile with a side-effecting tool earns the catalog, and a catalog this short is offered entry by entry.

The feed command prints the `avenor-inbox` feed. Poo starts that feed when the session opens. The registry command prints the delegation tools (`avenor_spawn`, `avenor_status`, `avenor_await`, `avenor_result`, `avenor_answer_permission`) beside `avenor_message` and `avenor_peers`. Poo resolves each `AVENOR_BIND_SESSION: session:id` to the session's own native ID, so the feed and every tool reach the same supervisor. Avenor starts one supervisor per poo session. When the feed exits, it stops the supervisor, so no service needs starting and no broker credentials need exporting.

## Delegating

`avenor_spawn` returns when the child is registered, not when its work is done. Keep the `runtime_id` and `answer_token` it reports. Use the id with `avenor_status`, `avenor_await` and `avenor_result`.

The child's lifecycle notices arrive in the inbox: a pending permission, then done, failed, timeout or killed. End your turn to receive them; the session wakes when one arrives. Each notice names the run and the label.

`avenor_await` reads a child's final output in one call instead. Pass `background: true` in every call: a foreground wait blocks your turn for up to the 36-minute window, and a notice cannot arrive in the meantime.

When the inbox delivers a child's ask, answer it with `avenor_message` and `action` set to `reply`. Use the `reply_to` ID the message carries. To message a child unprompted, set `action` to `tell` (which does not expect a reply) or `ask` (which waits for one reply). The action `withdraw` retracts an ask you sent.

A permission notice names the options the child offers. Answer it with `avenor_answer_permission`, passing the child's `answer_token` from its spawn result, the `runtime_id`, and one option ID.

To share an existing local supervisor, pass `--socket=/path/to.sock` to both `avenor manifest` commands. The feed attaches to that supervisor instead of starting one.

To link the per-session supervisor into a parent (global) Avenor broker tree, export `AVENOR_PARENT_BROKER_URL` and `AVENOR_PARENT_BROKER_TOKEN` in the host environment. Add `--parent-broker-env` to the feed command. It forwards both when set and omits them cleanly when unset.

## Nested delegation (orchestrator children)

Child profiles spawned by Avenor should set `feeds_defaults: false` and `cli_registry_defaults: false`, so they do not collide by name with the `avenor-inbox` feed and the `avenor_message` tool Avenor injects into every child session.

When a child itself needs to orchestrate nested runs (for example, a `review-manager` or `jockey`), pass `"delegation": true` on `avenor_spawn`. Avenor then injects the spawn, status, await, result and answer-permission entries beside `avenor_message` and `avenor_peers` in the child's single injected registry manifest. Those entries are pinned to the same supervisor and the child's own run ID. Grandchildren route their messages to that child's `avenor-inbox` rather than the main thread's inbox. Because poo offers CLI registry tools only on profiles with a side-effecting tool, orchestrator profiles must keep a side-effecting base (such as `base: code`, disabling `edit`/`write` if read-only). Leave `delegation` unset for leaf profiles.

See [Feeds & Daemon](../../docs/capabilities/feeds-and-daemon.md) for feed settings and [CLI Registry](../../docs/capabilities/cli-registry.md) for tool availability.
