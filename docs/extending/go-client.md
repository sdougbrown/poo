# The Go client package

A Go program talks to `poo serve` through the [`client` package](https://pkg.go.dev/github.com/sdougbrown/poo/client): one connection implementation that writes requests and demuxes the server's answers, events, permission asks and live-state hints. It imports the standard library and [the wire contract](/extending/wire-protocol) and nothing else, so a client depends on it without pulling the serving side of poo in.

## Start a connection

```go
conn := client.Start(stdout, stdin)                 // plain
conn := client.Start(stdout, stdin, client.WithLiveState())
conn := client.Start(stdout, stdin, client.WithView(protocol.ViewCapability{Version: protocol.ViewVersion}))
```

`Start` takes the server's output stream and the client's end of the request stream — the same pipes `poo serve` offers on standard input and output. The `WithLiveState` option turns the live-state contract on: the connection's handshake declares the capability, the reader wakes a puller for each change hint, and the pull methods become usable. A connection built without the option sends exactly what the caller's handshake says and receives no hints.

The handshake params must decode into `protocol.InitializeParams` on a live connection (the capability is injected by decoding and re-encoding them); a plain connection sends what the caller marshalled, and nothing else.

## Calls, events, asks

- `conn.Call(method, params, result)` sends one request and waits up to `CallTimeout` for its answer, decoding the result when the caller gave one. The methods and their params and results are [the wire protocol's](/extending/wire-protocol).
- `conn.Events()` is the stream of run events: a client reads it on its own goroutine and renders between reads. `EventBacklog` bounds how many wait; a full backlog fails the connection, because a client that stopped reading is a client that stopped.
- `conn.Asks()` delivers answerable permission requests in wire order. If the ask channel is full, the connection denies an incoming ask rather than leave the session waiting.
- `conn.Answer(ask.ID, result)` answers a request by echoing its transport ID. `conn.Done()` closes when the connection ends. `conn.Err()` reports why: `client.ErrServerClosed` when the server left, or `client.ErrEventBacklog` on overflow.

## The live-state contract

With `WithLiveState` on, the connection also exposes:

- `conn.ModelsReady() <-chan struct{}` — signals a catalog change. Multiple changes can share one signal. The channel closes with the connection.
- `conn.ReadModels(ctx)` — reads the current catalog without probing. Read once at startup and again on each signal.
- `conn.LiveReady() <-chan string` — a wake per `session/live_state_changed` hint, naming the session that changed. Hints naming an opening the connection no longer holds are dropped: the opening is learned from each create and load answer, so a reload starts the state over.
- `conn.LiveState(ctx, session)` — pulls the session's snapshot and returns it only when its revision is newer than the last one applied (`client.ErrNoNewState` otherwise), so a wake always produces a fresh state and a failed pull never loses the applied one. A pull for a session the connection never opened answers `client.ErrNoOpening` — a server without the live-state capability never registers one.

The state the pull returns is the [L1 state](/extending/wire-protocol#live-state) every client renders from.

## The view surface

`WithView` declares the [view surface](/extending/wire-protocol#view-surface) and the `live_state` capability it requires. The connection then also exposes:

- `conn.ViewReady() <-chan string` — a wake naming a session with a view update to take. The channel closes when the connection does.
- `conn.TakeView(session)` — returns the session's pending update and clears it. Every update since the last take is coalesced into it. A full update replaces what came before, a partial patches it, and a newer generation discards an older one.

A consumer that stops reading holds at most one pending update per session. It never stalls the connection or another session's view.

## Classify the failures

A connection failure says which one it was: the server leaving matches `client.ErrServerClosed`, an overflow matches `client.ErrEventBacklog`, and a repl or an embedder keys its shutdown on that classification rather than on message text.
