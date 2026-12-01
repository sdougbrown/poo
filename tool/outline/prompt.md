Outline:
- The outline lists the declarations a file holds, with the line range of each one, and never the body.
- Read the range an entry names instead of the whole file, and use grep to find where a declaration is used.
- Pass a line or a range to see only the declarations that overlap it, which is how a changed hunk finds its enclosing function.
- A row is indented under the declaration that contains it, so a method sits under its type.
- "partial" means the file did not parse cleanly or the analysis hit its limits, so the rows can be incomplete.
- The supported languages are Go, Python, TypeScript, JavaScript, Rust, C, C++, and Make. A .h file reports the C or C++ dialect it chose.
