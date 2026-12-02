Codegraph:
- The codegraph traces one symbol across the source tree. `defs` lists its declarations. `refs` lists its uses. `callers` lists call sites, each naming the function that contains it.
- Rows give path:line for a direct read follow-up. A use row names the function it sits in, or "-" at package level. A use seen inside a string literal is a mention, and its row says so.
- `defs` reads Go, Python, TypeScript and TSX, JavaScript and JSX, Rust, C, and C++; Makefiles are outline-only. `refs` and `callers` read Go, whose rows the parser resolves; the header says when a result carries name-matched candidates.
- outline reads one file's shape. Use outline to see what a file declares, and codegraph to find where a name lives.
- The search skips .git, node_modules and vendor, and reads source files of at most 1 MiB. A path argument narrows the search to one file or directory; the header reports files that failed to parse.
