Patch:
- The patch tool applies a V4A patch document: `*** Update File:`, `*** Add File:` and `*** Delete File:` sections. Each hunk is anchored on lines the file must hold.
- An update can rename its file: the section carries `*** Move to: <new path>` under its header.
- Hunk lines carry prefixes: a leading space for context, `-` for removed, `+` for added. The `@@` marker can carry the hunk's first context line after it.
- The patch is one transaction: every hunk matches before any file is written, and a failure names the section and leaves every file untouched.
- A hunk whose context matches more than one place is refused; anchor on more lines so the place is unambiguous.
- Edit replaces text you can name exactly, and is the cheaper tool for a small change. Patch carries the diff when the change spans hunks or files, or is mostly insertion.
