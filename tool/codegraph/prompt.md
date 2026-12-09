Codegraph:
- Use codegraph instead of grep to trace a symbol across files. `defs` lists declarations, `refs` lists uses, and `callers` lists functions that call it. To browse one file's declarations, pass `verb: "outline"` and its `path`.
- Rows give path:line for a direct read follow-up. Each use row names its enclosing function, or "-" at package level.
- A use inside a string literal is marked as a mention.
- It reads Go, Python, TypeScript and TSX, JavaScript and JSX, Rust, C, and C++. The header states how far rows are resolved, so read surprising rows before building on them.
- To browse a directory’s declarations, pass `verb: "defs"` and its `path` with no `symbol`. Use outline for a single file’s structure.
- The search skips .git, node_modules, and vendor, and reads source files up to 1 MiB. Pass path to narrow to one file or directory; the header reports files that failed to parse.
