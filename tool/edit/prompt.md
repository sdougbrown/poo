Edit:
- The edit replaces an exact string, so the old text must be in the file exactly as you wrote it, spacing included.
- The old text must appear once, unless replace_all is set: the edit fails loudly when it appears nowhere or more than once.
- An edit with an empty old text on a path that does not exist creates the file; to create one, Write is the tool.
- One call can carry several replacements to one file: pass edits, a list of {old, new, replace_all} items. Each item runs in order against the result of the one before. The file is written once, after every item has matched, so a failed item leaves the file untouched. Prefer one batched call to several edit calls on the same file. A batch cannot create a file or repeat an old text. Each replacement and the batch as a whole must change the file.
- A whitespace-only miss usually shows the exact JSON-quoted candidate and its line range. When it does, copy that text as the old text instead of re-reading the file.
- The result gives the path, replacement count, and the resulting lines with context (up to 3000 characters), or the failure reason. No read is needed to confirm.
