# Named local folders

This spike uses saved codemode scripts instead of a global current directory. Save the body of `save-folder.js` as `save-folder`. Then use codemode:

```js
await scripts.call('save-folder', {name: 'api', root: '/work/api'});
await scripts.call('save-folder', {name: 'web', root: '/work/web'});
```

Check that both saves succeeded. In a later call:

```js
const [api, web] = await Promise.all(['api', 'web'].map(name =>
  scripts.call('folder-' + name, {tool: 'read', path: 'README.md'})
));
text(api.text);
text(web.text);
```

Use `scripts.call('folder-api', {tool: 'bash', command: 'git status -sb'})` for a fresh shell. File calls support `read`, `grep`, `edit` and `write`. Use the existing scripts operations to inspect or remove aliases. Rebinding creates a revision. An alias names executable code, not a trusted directory or a sandbox.

## Permissions

Each nested call goes through normal policy. Registration grants nothing. Shell commands can leave the folder, and links can point elsewhere. Never authorize arbitrary shell commands based on the initial directory.

For a native version, offer a session-only read grant for a resolved local root and specific read tools. Check each opened target, keep hard denials, and revoke on removal, rebinding or root replacement. Show the resolved root and rights at approval. Keep writes and shell execution separate.

SSH and tmux are different targets. A host can carry credentials and a pane can change programs between calls. Do not send keystrokes or infer remote authority from a folder grant.
