// Command server is the language server the lsp package's tests
// launch: a stdio JSON-RPC process that answers the handful of methods
// the client speaks, with the locations a file names.
//
// The environment names a JSON answers file, a pid file, and a file
// the shutdown request's id is recorded to. The
// answers file holds the workspace/symbol rows, the reference rows and
// the incoming-call rows the server returns, each a list of
// {uri,line,name} objects; the server resolves relative paths against
// the directory it was launched in, so a test points them at its own
// workspace. The process writes its pid to the pid file, so a test
// that closes the client can prove no process was left.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/poo/ext/lsp/wire"
)

type location struct {
	URI  string `json:"uri"`
	Line int    `json:"line"`
	Name string `json:"name"`
}

type answers struct {
	Defs    []location `json:"defs"`
	Refs    []location `json:"refs"`
	Calls   []location `json:"calls"`
	Outline []location `json:"outline"`
}

func main() {
	pidPath := os.Getenv("LSP_FIXTURE_PIDFILE")
	if pidPath != "" {
		_ = os.WriteFile(pidPath, []byte(fmt.Sprintf("%d", os.Getpid())), 0o644)
	}
	var ans answers
	if path := os.Getenv("LSP_FIXTURE_ANSWERS"); path != "" {
		data, err := os.ReadFile(path)
		if err == nil {
			_ = json.Unmarshal(data, &ans)
		}
	}
	root, _ := os.Getwd()
	in := bufio.NewReader(os.Stdin)
	// A silent server serves nothing: it stays alive reading its stdin
	// and never answers, so a handshake against it cannot complete.
	if os.Getenv("LSP_FIXTURE_SILENT") != "" {
		for {
			if _, ok := readMessage(in); !ok {
				return
			}
		}
	}
	request := func(id int, method string) {
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": map[string]any{}})
		if err != nil {
			return
		}
		fmt.Printf("Content-Length: %d\r\n\r\n%s", len(body), body)
	}
	for {
		body, ok := readMessage(in)
		if !ok {
			return
		}
		var frame struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &frame); err != nil {
			continue
		}
		if frame.Error != nil {
			// The client's reply to a request the server made: a test
			// that wants the reply reads it here.
			if path := os.Getenv("LSP_FIXTURE_ERRREPLYFILE"); path != "" {
				_ = os.WriteFile(path, []byte(fmt.Sprintf(`{"id":%d,"code":%d}`, *frame.ID, frame.Error.Code)), 0o644)
			}
		}
		if frame.ID == nil {
			if frame.Method == "exit" {
				return
			}
			continue
		}
		switch frame.Method {
		case "initialize":
			reply(frame.ID, map[string]any{"capabilities": map[string]any{}})
			// A chatty server asks for something of its own right after
			// the handshake; the client answers it so the pipe keeps
			// moving.
			if os.Getenv("LSP_FIXTURE_SERVERREQUEST") != "" {
				request(99, "window/workDoneProgress/create")
			}
		case "textDocument/documentSymbol":
			var params struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(frame.Params, &params)
			rows := []map[string]any{}
			for _, sym := range ans.Outline {
				uri := fileURI(root, sym.URI)
				if uri != params.TextDocument.URI {
					continue
				}
				rows = append(rows, map[string]any{
					"name":     sym.Name,
					"kind":     12,
					"location": map[string]any{"uri": uri, "range": rangeAt(sym.Line)},
				})
			}
			// The spec's hierarchical shape: the first declaration
			// spans the rest as its children, with no location of its
			// own — the shape gopls and rust-analyzer return.
			if os.Getenv("LSP_FIXTURE_HIERARCHICAL") != "" && len(rows) > 0 {
				children := []map[string]any{}
				for _, sym := range ans.Outline[1:] {
					uri := fileURI(root, sym.URI)
					if uri != params.TextDocument.URI {
						continue
					}
					children = append(children, map[string]any{
						"name": sym.Name, "kind": 12,
						"range": rangeAt(sym.Line), "selectionRange": rangeAt(sym.Line),
					})
				}
				first := ans.Outline[0]
				reply(frame.ID, []map[string]any{{
					"name": first.Name, "kind": 12,
					"range": rangeAt(first.Line), "selectionRange": rangeAt(first.Line),
					"children": children,
				}})
				break
			}
			reply(frame.ID, rows)
		case "shutdown":
			if path := os.Getenv("LSP_FIXTURE_SHUTDOWNFILE"); path != "" {
				_ = os.WriteFile(path, []byte(fmt.Sprintf("%d", *frame.ID)), 0o644)
			}
			reply(frame.ID, nil)
		case "workspace/symbol":
			var params struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal(frame.Params, &params)
			rows := []map[string]any{}
			for _, def := range ans.Defs {
				if def.Name == params.Query {
					rows = append(rows, row(def, root, "name"))
				}
			}
			// A colliding server asks for something under the id the
			// pending call holds, before its answer goes out: the
			// client must answer the request and still deliver the
			// call's own response, not hand the request to the call.
			if os.Getenv("LSP_FIXTURE_COLLIDE") != "" {
				request(2, "window/workDoneProgress/create")
			}
			reply(frame.ID, rows)
		case "textDocument/references":
			// References are spec-shaped: top-level uri and range.
			rows := []map[string]any{}
			for _, ref := range ans.Refs {
				rows = append(rows, map[string]any{
					"uri":   fileURI(root, ref.URI),
					"range": rangeAt(ref.Line),
				})
			}
			reply(frame.ID, rows)
		case "textDocument/prepareCallHierarchy":
			// The client sends the textDocument and position at the top
			// level of params, the way a real server reads them, so the
			// item echoes the request it was given.
			var params struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				Position struct {
					Line      int `json:"line"`
					Character int `json:"character"`
				} `json:"position"`
			}
			_ = json.Unmarshal(frame.Params, &params)
			if params.TextDocument.URI == "" {
				// A prepare without a document is a request the client
				// does not send: an empty answer makes the round trip
				// fail rather than paper over a changed request shape.
				reply(frame.ID, []map[string]any{})
				continue
			}
			item := map[string]any{
				"name":           "caller",
				"kind":           12,
				"uri":            params.TextDocument.URI,
				"range":          rangeAt(params.Position.Line),
				"selectionRange": rangeAt(params.Position.Line),
			}
			reply(frame.ID, []map[string]any{item})
		case "callHierarchy/incomingCalls":
			rows := []map[string]any{}
			for _, call := range ans.Calls {
				rows = append(rows, map[string]any{
					"from": map[string]any{
						"name":           call.Name,
						"kind":           12,
						"uri":            fileURI(root, call.URI),
						"range":          rangeAt(call.Line),
						"selectionRange": rangeAt(call.Line),
					},
				})
			}
			reply(frame.ID, rows)
		default:
			reply(frame.ID, nil)
		}
	}
}

func row(loc location, root, nameField string) map[string]any {
	out := map[string]any{
		"uri": fileURI(root, loc.URI),
		"location": map[string]any{
			"uri":   fileURI(root, loc.URI),
			"range": rangeAt(loc.Line),
		},
	}
	if nameField != "" {
		out[nameField] = loc.Name
		out["kind"] = 12
	}
	return out
}

func rangeAt(line int) map[string]any {
	return map[string]any{
		"start": map[string]any{"line": line, "character": 0},
		"end":   map[string]any{"line": line, "character": 1},
	}
}

func fileURI(root, rel string) string {
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) {
		return wire.PathToURI(rel)
	}
	return wire.PathToURI(filepath.Join(root, rel))
}

func reply(id *int, result any) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *id, "result": result})
	if err != nil {
		return
	}
	fmt.Printf("Content-Length: %d\r\n\r\n%s", len(body), body)
}

func readMessage(in *bufio.Reader) ([]byte, bool) {
	length := -1
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return nil, false
		}
		trimmed := trimEOL(line)
		if trimmed == "" {
			break
		}
		if len(trimmed) > 15 && trimmed[:15] == "Content-Length:" {
			fmt.Sscanf(trimmed[15:], "%d", &length)
		}
	}
	if length <= 0 {
		return nil, false
	}
	body := make([]byte, length)
	if _, err := in.Read(body); err != nil {
		return nil, false
	}
	return body, true
}

func trimEOL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
