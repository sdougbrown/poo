Codegraph:
- The codegraph traces one symbol across the source tree: `defs` lists its declarations, `refs` lists its uses, and `callers` lists the functions that call it. Rows give path:line for a direct read follow-up, and a use row names the function it sits in, or "-" at package level.
- The tool reads Go, Python, TypeScript and TSX, JavaScript and JSX, and Rust. Go rows are resolved by the parser; the other languages' rows come from declaration queries. Rows match by name, and the header states how far a row is resolved; read a surprising row before building on it.
- outline reads one file's shape. Use outline to see what a file declares, and codegraph to find where a name lives.
- The search skips .git, node_modules and vendor, and reads source files of at most 1 MiB. A path argument narrows the search to one file or directory.
