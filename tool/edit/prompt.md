Edit:
- The edit replaces an exact string, so the old text must be in the file exactly as you wrote it, spacing included.
- The old text must appear once, unless replace_all is set: the edit fails loudly when it appears nowhere or more than once.
- An edit with an empty old text on a path that does not exist creates the file; to create one, Write is the tool.
- One call may batch several replacements to one file through edits, a list of {old, new, replace_all} items. The items run in order, each against the result of the one before, and the file is written once when all have matched: a failed item leaves the file untouched. Batch instead of making several edit calls to the same file. A batch cannot create a file, and two items may not replace the same old text.
- The result gives the path, the replacement count, or the failure reason; no read is needed to confirm.
