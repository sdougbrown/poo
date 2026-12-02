Codegraph:
<<<<<<< HEAD
- The codegraph traces one symbol across the source tree. `defs` lists its declarations. `refs` lists its uses. `callers` lists call sites, each naming the function that contains it.
- Rows give path:line for a direct read follow-up. A use row names the function it sits in, or "-" at package level. A use seen inside a string literal is a mention, and its row says so.
- It reads Go, Python, TypeScript and TSX, JavaScript and JSX, Rust, C, and C++. Go rows are resolved by the parser; the other languages' rows are name-based candidates, and the header says which.
=======
- The codegraph traces one symbol across the source tree: `defs` lists its declarations, `refs` lists its uses, and `callers` lists the functions that call it. Rows give path:line for a direct read follow-up, and a use row names the function it sits in, or "-" at package level.
- It reads Go, Python, TypeScript and TSX, JavaScript and JSX, Rust, C, and C++. Rows match by name; the header states how far each row is resolved, so read a surprising row before building on it.
>>>>>>> d5fd5e6 (🔬 Add C and C++ to the codegraph and restate the guidance)
- outline reads one file's shape. Use outline to see what a file declares, and codegraph to find where a name lives.
- The search skips .git, node_modules and vendor, and reads source files of at most 1 MiB. A path argument narrows the search to one file or directory; the header reports files that failed to parse.
