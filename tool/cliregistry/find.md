Find a tool:
- Call find_tool with a tool name, comma-separated names, keywords, regex pattern, or what you want to do. It returns the matching tools, best first, with their arguments.
{{- if .HasDeferred}}
- Built-in tools whose description says "Schema deferred" can be called directly after loading their schema with find_tool. Load what you need before first use (for example, `find_tool({"intent": "bash, read, edit"})`).
{{- end}}
- Registered commands and MCP (Model Context Protocol) tools appear alongside deferred tools when available. Each hit names the direct tool or its dispatcher (`call_cli` or `call_mcp`).
- Call find_tool when you need a tool you have not loaded yet, not before every call.
- find_tool narrows the list; it never chooses for you.
