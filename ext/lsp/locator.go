package lsp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/ext/lsp/manifest"
	"github.com/sdougbrown/poo/safety/exec"
)

// callTimeout bounds one server round trip. A slower answer is a
// failed answer: the tool falls back to its own resolution rather
// than stall a turn.
const callTimeout = 10 * time.Second

// startTimeout bounds the initialize handshake.
const startTimeout = 15 * time.Second

// Locator is the resolver the codegraph tool consults before its own
// parsers: it owns the servers a manifest declares and answers for the
// file extensions they claim. A nil Locator, or one with no server for
// the extension, leaves the tool's own resolution standing.
type Locator struct {
	// Set is the manifest set the servers were declared in.
	Set *manifest.Set
	// Scrub is the host environment's scrub rule, applied at launch.
	Scrub exec.Scrub
	// HostEnv looks a variable up in the host environment, for a
	// manifest's ${NAME} references. A nil HostEnv resolves none, so
	// a manifest that names one fails its launch.
	HostEnv func(string) (string, bool)

	mu           sync.Mutex
	clients      map[string]*Client
	lastAnswered map[string]bool
}

// NewLocator builds a locator over the manifest set. A nil set is a
// locator that answers for nothing.
func NewLocator(set *manifest.Set, scrub exec.Scrub) *Locator {
	return &Locator{Set: set, Scrub: scrub, clients: map[string]*Client{}, lastAnswered: map[string]bool{}}
}

// SymbolAnswers answers a name-addressed verb for every configured
// server: it resolves the symbol's declaration sites first, then
// collects the verb's rows from each one. Rows outside base are
// dropped: the tool reports the tree it walked. It reports whether any
// server answered, and the note a failed server wants in the header.
//
// A base that names a file scopes the dispatch: only the server that
// claims the file's extension is asked, the way the set's own dispatch
// answers for the extension, so a query about one file never starts
// the servers that cannot answer for it.
//
// A defs verb resolves to the declaration sites themselves; the tool
// skips its own walk for the extensions the servers claim, so the two
// resolutions do not double-report one file.
func (l *Locator) SymbolAnswers(ctx context.Context, verb, symbol, base, dir, sessionID string) (rows []Answer, answered bool, note string) {
	if l == nil || l.Set == nil || symbol == "" {
		return nil, false, ""
	}
	var notes []string
	seen := map[string]bool{}
	add := func(loc Location, kind int, name, server string) {
		key := loc.URI + ":" + itoa(loc.Range.Start.Line)
		if seen[key] {
			return
		}
		seen[key] = true
		rows = append(rows, Answer{Loc: loc, Kind: kind, Name: name, Server: server})
	}
	// A query scoped to one file is that file's claiming server's to
	// answer: any other selected server would launch, pay its
	// workspace/symbol round trip, and return nothing the base keeps.
	// The base names a file only when the caller scoped the search to
	// one, and a file no server claims resolves through none of them.
	var holder string
	if info, err := os.Stat(base); err == nil && !info.IsDir() {
		if server, ok := l.Set.ForExtension(strings.ToLower(filepath.Ext(base))); ok {
			holder = server.Name
		}
	}
	for _, name := range l.Set.Names() {
		if holder != "" && name != holder {
			continue
		}
		client, err := l.clientByName(name, dir, sessionID)
		if err != nil {
			notes = append(notes, name+": "+err.Error())
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		defs, err := client.DefinitionsDetailed(callCtx, symbol)
		cancel()
		if err != nil {
			notes = append(notes, name+": "+err.Error())
			continue
		}
		answered = true
		l.mu.Lock()
		l.lastAnswered[name] = true
		l.mu.Unlock()
		if verb == "defs" {
			for _, def := range FilterAnswers(defs, base) {
				add(def.Loc, def.Kind, def.Name, def.Server)
			}
			continue
		}
		// For refs and callers the definitions are anchor points, not
		// rows: one defined outside the walked tree still has its uses
		// inside it. Only the edges are filtered to base.
		for _, def := range defs {
			callCtx, cancel := context.WithTimeout(ctx, callTimeout)
			switch verb {
			case "refs":
				edges, err := client.References(callCtx, def.Loc, false)
				cancel()
				if err != nil {
					notes = append(notes, name+": "+err.Error())
					continue
				}
				for _, edge := range FilterPaths(edges, base) {
					add(edge, 0, def.Name, name)
				}
			case "callers":
				sites, err := client.IncomingCalls(callCtx, def.Loc)
				cancel()
				if err != nil {
					notes = append(notes, name+": "+err.Error())
					continue
				}
				for _, site := range sites {
					for _, loc := range FilterPaths([]Location{site.Loc}, base) {
						add(loc, site.Kind, site.Name, name)
					}
				}
			default:
				cancel()
			}
		}
	}
	return rows, answered, strings.Join(notes, "; ")
}

// clientByName returns the running server for a manifest name,
// starting it on first use in dir for the session. A server already
// running for another directory is stopped and restarted: one
// session's root is the root its answers resolve against.
func (l *Locator) clientByName(name, dir, sessionID string) (*Client, error) {
	if dir == "" {
		dir = "."
	}
	dir = canonicalPath(dir)
	l.mu.Lock()
	defer l.mu.Unlock()
	if client, ok := l.clients[name]; ok {
		if err := client.Err(); err != nil {
			// A client that failed — stream ended, launch broke — is
			// not retained: drop it so a later call starts a fresh
			// server instead of answering from the corpse.
			delete(l.clients, name)
			return nil, err
		}
		if client.Dir() == dir {
			return client, nil
		}
		client.Close()
		delete(l.clients, name)
	}
	server, ok := l.Set.Lookup(name)
	if !ok {
		return nil, errNoServer(name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	client, err := New(ctx, server, dir, l.Scrub, LaunchOptions{SessionID: sessionID, HostEnv: l.HostEnv})
	if err != nil {
		return nil, err
	}
	l.clients[server.Name] = client
	return client, nil
}

func errNoServer(name string) error {
	return fmt.Errorf("no server named %s is configured", name)
}

func itoa(n int) string {
	return fmt.Sprintf("%d", n)
}

// Handles reports whether a server claims the extension. It launches
// nothing: the first call that needs the server starts it.
func (l *Locator) Handles(ext string) bool {
	if l == nil || l.Set == nil {
		return false
	}
	_, ok := l.Set.ForExtension(ext)
	return ok
}

// AnsweredExtensions returns the extensions of the servers that
// answered in the last SymbolAnswers or Outline call: the set a caller
// may skip its own walk for. A server that failed or answered nothing
// leaves its extension out, so the caller's fallback stands.
func (l *Locator) AnsweredExtensions() map[string]bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	exts := map[string]bool{}
	for name := range l.lastAnswered {
		if server, ok := l.Set.Lookup(name); ok {
			for _, ext := range server.Extensions {
				exts[ext] = true
			}
		}
	}
	return exts
}

// ClaimedExtensions returns every extension the manifest's servers
// claim, lowercased, each with its leading dot.
func (l *Locator) ClaimedExtensions() map[string]bool {
	exts := map[string]bool{}
	if l == nil || l.Set == nil {
		return exts
	}
	for _, name := range l.Set.Names() {
		server, ok := l.Set.Lookup(name)
		if !ok {
			continue
		}
		for _, ext := range server.Extensions {
			exts[ext] = true
		}
	}
	return exts
}

// Outline answers the file's shape for one file: the declarations the
// claiming server resolves in it. The dispatch is the file's own: only
// the server claiming the file's extension is asked — a file no server
// claims resolves through none — and it reports whether a server
// answered, and the note a failed server wants in the header.
func (l *Locator) Outline(ctx context.Context, path, dir, sessionID string) (rows []Answer, answered bool, note string) {
	if l == nil || l.Set == nil || path == "" {
		return nil, false, "no language server is configured"
	}
	holder, ok := l.Set.ForExtension(strings.ToLower(filepath.Ext(path)))
	if !ok {
		return nil, false, "no configured language server claims " + strings.ToLower(filepath.Ext(path))
	}
	client, err := l.clientByName(holder.Name, dir, sessionID)
	if err != nil {
		return nil, false, holder.Name + ": " + err.Error()
	}
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	syms, err := client.DocumentSymbols(callCtx, path)
	cancel()
	if err != nil {
		return nil, false, holder.Name + ": " + err.Error()
	}
	answered = true
	l.mu.Lock()
	l.lastAnswered[holder.Name] = true
	l.mu.Unlock()
	// The request names the file, and the rows keep to it: a server
	// that answers elsewhere does not report through the outline.
	rows = append(rows, FilterAnswers(syms, path)...)
	return rows, answered, ""
}

// Stop shuts every server the locator started. A session calls it when
// its work ends; the locator is not usable after.
func (l *Locator) Stop() {
	if l == nil {
		return
	}
	l.mu.Lock()
	clients := make([]*Client, 0, len(l.clients))
	for _, client := range l.clients {
		clients = append(clients, client)
	}
	l.clients = map[string]*Client{}
	l.mu.Unlock()
	for _, client := range clients {
		client.Close()
	}
}

// FilterPaths narrows locations to the tree the tool walked: a
// location outside base is not a row this answer reports.
func FilterPaths(locs []Location, base string) []Location {
	canonBase := canonicalPath(base)
	kept := make([]Location, 0, len(locs))
	for _, loc := range locs {
		path, ok := URIToPath(loc.URI)
		if !ok {
			continue
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(canonBase, canonicalPath(abs))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		kept = append(kept, loc)
	}
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].URI != kept[j].URI {
			return kept[i].URI < kept[j].URI
		}
		return kept[i].Range.Start.Line < kept[j].Range.Start.Line
	})
	return kept
}

// canonicalPath resolves symlinks and Windows 8.3 short path segments along p,
// walking up to the deepest existing ancestor when p itself does not exist on
// disk.
func canonicalPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	var tail []string
	cur := filepath.Clean(p)
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved
		}
	}
}

// FilterAnswers narrows resolved rows the way FilterPaths narrows
// locations, keeping each row's kind and name.
func FilterAnswers(answers []Answer, base string) []Answer {
	locs := make([]Location, 0, len(answers))
	for _, a := range answers {
		locs = append(locs, a.Loc)
	}
	kept := FilterPaths(locs, base)
	byKey := make(map[string]Answer, len(answers))
	for _, a := range answers {
		byKey[a.Loc.URI+":"+itoa(a.Loc.Range.Start.Line)] = a
	}
	out := make([]Answer, 0, len(kept))
	for _, loc := range kept {
		if a, ok := byKey[loc.URI+":"+itoa(loc.Range.Start.Line)]; ok {
			out = append(out, a)
		}
	}
	return out
}
