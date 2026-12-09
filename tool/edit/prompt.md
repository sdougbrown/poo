Edit:
- The edit replaces an exact string, so the old text must be in the file exactly as you wrote it, spacing included.
- The old text must appear once, unless replace_all is set: the edit fails loudly when it appears nowhere or more than once.
- An edit with an empty old text on a path that does not exist creates the file; to create one, Write is the tool.
- One call can carry several replacements to one file: pass edits, a list of {old, new, replace_all} items. Each item runs in order against the result of the one before. The file is written once, after every item has matched, so a failed item leaves the file untouched. Prefer one batched call to several edit calls on the same file. A batch cannot create a file; the singular edit with an empty old text does that. Two items also cannot replace the same old text.
- The result gives the path, the replacement count, or the failure reason; no read is needed to confirm.
