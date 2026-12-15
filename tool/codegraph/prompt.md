Codegraph:
- Use codegraph instead of grep to trace a symbol across files. `defs` lists declarations, `refs` lists uses, and `callers` lists functions that call it.
- Rows give path:line for a direct read follow-up. Each use row names its enclosing function, or "-" at package level.
- A use inside a string literal is marked as a mention.
- It reads Go, Python, TypeScript and TSX, JavaScript and JSX, Rust, C, and C++. Go refs and callers are parser-resolved; other languages' rows are name-based candidates. Configured language servers can replace candidates with resolved rows, marked lsp-resolved in the header.
- To browse a directory’s or a file’s declarations, pass `verb: "defs"` and its `path` with no `symbol`.
- The search skips .git, node_modules, and vendor, and reads source files up to 1 MiB. Pass path to narrow to one file or directory; the header reports files that failed to parse.
{{- if .Semantic }}
- `semantic` takes a natural-language query in `symbol` and returns scored chunk locations. It reranks a keyword prefilter, which limits recall.
{{- end }}
