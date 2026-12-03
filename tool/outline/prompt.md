Outline:
- Use outline before reading a large source file. It lists every declaration with its line range and omits the bodies.
- Read only the line range an entry names instead of the whole file. Use codegraph to trace where a declaration is used across files.
- Pass a line or a range to see only overlapping declarations, so a changed hunk finds its enclosing function.
- A row is indented under the declaration that contains it, so a method sits under its type.
- "partial" means the file did not parse cleanly or analysis hit its limits, so rows can be incomplete.
- Supported languages: Go, Python, TypeScript, JavaScript, Rust, C, C++, and Make. A .h file reports the C or C++ dialect it chose.
