Find a tool:
- Call find_tool with a tool name, keywords, regex pattern, or what you want to do. It returns the matching tools, best first, with their arguments.
- The offerings are the registered commands and the MCP (Model Context Protocol) tools of this session's servers, together.
- Each hit names the tool that calls it: call_cli for a registered command, and call_mcp for an MCP tool. The hit also says which name to pass.
- Call find_tool when you need a tool you have not used before, not before every call.
- find_tool narrows the list; it never chooses for you.
