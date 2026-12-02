Codegraph:
- The codegraph answers one symbol's questions across files: defs lists its declarations, refs lists its uses, callers lists the functions that call it.
- Go rows are resolved by the parser; other languages' rows, and the call edges of every language, are name-based candidates, and the header says so. Verify a surprising row with read before building on it.
- Rows carry path:line, so a read of that range follows up directly. A ref row names the function it sits in, or "-" at package level.
- outline lists what one file declares; codegraph finds where a symbol lives across the tree. Use outline to read a file's shape, codegraph to trace a name.
- The search skips .git, node_modules and vendor, and reads source files of at most 1 MiB. A path argument narrows the search to one file or directory.
