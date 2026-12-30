Deferred MCP (Model Context Protocol) tools: call {{.Find}} to load descriptions and arguments before first use. Call them via {{.Call}} with "{{.Argument}}" as "server/tool" and an "args" object.
{{range .Deferred}}
{{.Server}}: {{.Tools}}{{end}}
