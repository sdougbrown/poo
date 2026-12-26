// Save this body as a codemode script named save-folder.
const {name, root} = args;
if (!/^[a-z][a-z0-9-]{0,30}$/.test(name) || typeof name !== 'string') throw Error('Invalid folder name');
if (typeof root !== 'string' || !root.startsWith('/') || /[\x00-\x1f]/.test(root)) throw Error('Expected an absolute local path');

async function inFolder(root, args, input) {
  const {tool, ...options} = args;
  if (tool === 'bash') {
    if (typeof options.command !== 'string' || options.saved || options.background) throw Error('Expected an inline foreground command');
    const quoted = "'" + root.replaceAll("'", "'\\''") + "'";
    return tools.bash({...options, command: `cd -- ${quoted} || exit 1\n${options.command}`});
  }
  if (!['read', 'grep', 'edit', 'write'].includes(tool)) throw Error('Unsupported folder tool');
  const path = options.path ?? (tool === 'grep' ? '.' : '');
  if (typeof path !== 'string' || !path || path.startsWith('/') || path.split('/').includes('..')) throw Error('Expected a relative path');
  return tools[tool]({...options, path: root + '/' + path});
}

const script = `return (${inFolder.toString()})(${JSON.stringify(root)}, args, input)`;
const saved = await tools.scripts({action: 'save', name: `folder-${name}`, script});
text(saved);
