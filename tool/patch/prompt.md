Patch:
- The patch tool applies a V4A patch document: `*** Update File:`, `*** Add File:` and `*** Delete File:` sections. Each hunk is anchored on lines the file must hold.
- An update can rename its file: the section carries `*** Move to: <new path>` under its header.
- Start each hunk with `@@`. You can put the first context line after the marker.
- Prefix lines with a space for context, `-` for removals, or `+` for additions. Each hunk needs at least one `+` or `-` line.
- The patch is one transaction: every hunk matches before any file is written, and a failure names the section and leaves every file untouched.
- A hunk whose context matches more than one place is refused; anchor on more lines so the place is unambiguous.
- Edit replaces text you can name exactly, and is the cheaper tool for a small change. Patch carries the diff when the change spans hunks or files, or is mostly insertion.
- The result names each changed file and includes a bounded unified diff (up to 3000 characters), or the failure reason. No read is needed to confirm.
