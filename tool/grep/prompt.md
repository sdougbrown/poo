Grep:
- Pass a file or directory as `path` (defaults to the working directory); leading `~/` expands to the home directory.
- The pattern is an RE2 regular expression, matched line by line, and the output is "path:line:text".
- Set `ignore_case` (alias `-i`) for case-insensitive matching, `after_context` (alias `-A`) for trailing context lines in content mode, and `limit` (alias `head_limit`) to cap results.
- Use the files_with_matches mode to find the files that hold a pattern, and the count mode to see how often it occurs.
- The glob filter is matched against the path relative to the search root (or the file name when `path` is a file), for example "*.go".
- An empty pattern in the files_with_matches mode lists the files.
- Inside a git work tree the ignore rules hold for directory searches, and outside one every file under the root is searched. Explicitly naming a file searches that file directly.
- The last line says how many results were left out, and how many protected files were skipped.
