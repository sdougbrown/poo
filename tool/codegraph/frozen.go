package codegraph

import (
	"context"
	"os"
	"sync"
)

const frozenBudget = 64 << 20

// frozenIndex retains only successful parses. It never holds the lock while
// opening or parsing a file. Concurrent misses may parse the same file twice.
// Once full, the index keeps its entries and parses misses without retaining them.
type frozenIndex struct {
	mu      sync.Mutex
	used    int64
	full    bool
	entries map[frozenKey]frozenFile
}

type frozenKey struct {
	path string
	defs bool // Tree-sitter declarations and references use different parsers.
}

type frozenFile struct {
	goFile *goFile
	defs   []row
	refs   map[string][]row
}

func (i *frozenIndex) search(ctx context.Context, path, ext, symbol, verb, base string) ([]row, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := frozenKey{path: path, defs: ext != ".go" && verb == "defs"}
	i.mu.Lock()
	parsed, hit := i.entries[key]
	hasRoom := !i.full
	i.mu.Unlock()
	rel := displayPath(path, base)
	if hit {
		// The path gates ran before lookup. Open again so a cache hit also
		// respects current filesystem access without rereading the source.
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		f.Close()
		return parsed.search(symbol, verb, rel), nil
	}
	if !hasRoom {
		return fileRows(ctx, path, ext, symbol, verb, base)
	}
	data, err := readSource(path, base)
	if err != nil {
		return nil, err
	}
	// Charge for the entry, retained strings and slices, and estimated Go
	// AST overhead. This budget does not cover transient parser allocations.
	cost := 256 + int64(len(path))
	switch {
	case ext == ".go":
		parsed.goFile, err = parseGo(path, data)
		cost += 32 * int64(cap(data))
	case key.defs:
		parsed.defs, err = treeDefsData(ctx, "", ext, "", "", data)
		cost += 128 * int64(cap(parsed.defs))
		for _, r := range parsed.defs {
			cost += int64(len(r.name))
		}
	default:
		parsed.refs = make(map[string][]row)
		err = visitTreeRefs(ext, "", data, func(name string, r row) {
			parsed.refs[name] = append(parsed.refs[name], r)
		})
		for name, rows := range parsed.refs {
			cost += 64 + int64(len(name)) + 128*int64(cap(rows))
			for _, r := range rows {
				cost += int64(len(r.name))
			}
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil {
		i.mu.Lock()
		if _, exists := i.entries[key]; !exists && !i.full {
			if cost <= frozenBudget-i.used {
				if i.entries == nil {
					i.entries = make(map[frozenKey]frozenFile)
				}
				i.entries[key] = parsed
				i.used += cost
			} else {
				i.full = true
			}
		}
		i.mu.Unlock()
	}
	return parsed.search(symbol, verb, rel), err
}

func (f frozenFile) search(symbol, verb, rel string) []row {
	if f.goFile != nil {
		return f.goFile.search(symbol, verb, rel)
	}
	var rows []row
	if verb == "defs" {
		for _, r := range f.defs {
			if symbol == "" || r.name == symbol {
				r.path = rel
				rows = append(rows, r)
			}
		}
		return rows
	}
	for _, r := range f.refs[symbol] {
		if includeTreeRef(verb, r) {
			r.path = rel
			rows = append(rows, r)
		}
	}
	return dedup(rows)
}
