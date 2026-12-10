# Follow GitHub review feedback with git-feedback

Use this manifest to follow one GitHub pull request or issue: the session
subscribes to a target and wakes as review feedback on it is collected.
The feed runs the [git-feedback](https://github.com/sdougbrown/git-feedback)
CLI's `feed` command, which manages its own watch cursor — a durable
session resumes where it stopped across restarts, and each busy episode
(a review landing with its comments) is coalesced into one wake-up.

## Set up

1. Put `git-feedback` on `PATH` (v0.9.0 or later — earlier builds have no
   `feed` command) and authenticate its `gh` CLI credential
   (`gh auth login`).

2. Add the manifest to your existing poo settings. Replace the path with
   your checkout path:

   ```yaml
   feeds:
     paths: [~/Code/poo/_examples/git-feedback/feeds.json]
   ```

   If you already have paths under the key, append the new path to the
   list. Alternatively, copy `feeds.json` into poo's default feeds
   directory (`$XDG_CONFIG_HOME/poo/feeds/`), and no settings file names
   it. A settings file or profile that sets `feeds.defaults: false` needs
   the explicit path.

3. Subscribe from a session. The feed is optional and scoped, so nothing
   starts until the model calls:

   ```json
   {"feed": "git-feedback", "scope": {"url": "https://github.com/owner/name/pull/7"}}
   ```

   The scope pattern accepts pull request (`/pull/N`) and issue
   (`/issues/N`) URLs only. With `on_idle: wake`, the first delivered
   batch starts a run; `max_pending: 4` keeps the queue shallow, and
   undelivered events stay replayable through the CLI's `inbox`/`wait`.

## How the pieces bind

- poo resolves the subscribed URL only through the `GIT_FEEDBACK_URL:
  scope:url` env reference — the command argv passes through literally —
  and the `sh -c` wrapper expands it into the positional the CLI requires.
- `--include-self` is deliberate: the CLI's default would silently drop
  events the stream's own account authored, and the session's question
  filter can make that decision instead (drop your own `AI Agent`
  comments, deliver everyone else's). Set the question when subscribing:

  ```json
  {
    "feed": "git-feedback",
    "scope": {"url": "https://github.com/owner/name/pull/7"},
    "prompt": "Does this message report feedback from a human rather than the agent's own AI Agent comments?",
    "min_no_probability": 0.9
  }
  ```

- `restart: true` pairs with the CLI's self-managed cursor: an attempt
  that dies (network loss, protocol fault) restarts with backoff and
  resumes from the stored position instead of replaying.
- The store the feed uses is the same one interactive `git-feedback`
  commands use, so a session's feed and a terminal `git-feedback inbox`
  share one observation stream.

The feed targets one URL per subscription. Subscribe once per pull
request or issue you follow.
