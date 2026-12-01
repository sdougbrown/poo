package gosymbols

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
)

const (
	maxDirectoryEntries = 4096
	maxPackageFiles     = 128
	maxPackageBytes     = 4 << 20
)

func references(ctx context.Context, s workspace, q query, rel string, fset *token.FileSet, anchor *ast.File, src []byte, partial bool) (string, []string, error) {
	id := identifierAt(fset, anchor, q.Line, q.Column)
	if id == nil {
		return "", nil, fmt.Errorf("no identifier at %s:%d:%d", displayPath(rel), q.Line, q.Column)
	}
	if match, err := selected(rel, src); err != nil || !match || importsC(anchor) {
		return "", nil, fmt.Errorf("file does not match the host build context: %s", displayPath(rel))
	}
	dir := filepath.Dir(rel)
	if err := s.check(dir); err != nil {
		return "", nil, err
	}
	folder, err := s.root.Open(dir)
	if err != nil {
		return "", nil, err
	}
	defer folder.Close()
	entries, err := folder.ReadDir(maxDirectoryEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", nil, err
	}
	if len(entries) > maxDirectoryEntries {
		return "", nil, fmt.Errorf("package directory exceeds the scan limit")
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return cmp.Compare(a.Name(), b.Name()) })

	files := []*ast.File{anchor}
	count, remaining := 1, maxPackageBytes-len(src)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		name := filepath.Join(dir, entry.Name())
		if entry.IsDir() || name == rel || filepath.Ext(name) != ".go" {
			continue
		}
		if count >= maxPackageFiles || remaining <= 0 {
			partial = true
			break
		}
		count++
		data, err := s.read(name)
		if err != nil {
			partial = true
			continue
		}
		remaining -= len(data)
		if remaining < 0 {
			partial = true
			break
		}
		match, err := selected(name, data)
		if err != nil {
			partial = true
			continue
		}
		if !match {
			continue
		}
		file, err := parser.ParseFile(fset, name, data, parser.SkipObjectResolution)
		if file == nil || file.Name == nil || file.Name.Name == "" {
			partial = true
			continue
		}
		if file.Name.Name == anchor.Name.Name && !importsC(file) {
			partial = partial || err != nil
			files = append(files, file)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	return resolve(fset, id, files, partial)
}

func selected(path string, data []byte) (bool, error) {
	buildContext := build.Default
	buildContext.CgoEnabled = false
	buildContext.OpenFile = func(string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	return buildContext.MatchFile(filepath.Dir(path), filepath.Base(path))
}

func importsC(file *ast.File) bool {
	return slices.ContainsFunc(file.Imports, func(spec *ast.ImportSpec) bool {
		name, _ := strconv.Unquote(spec.Path.Value)
		return name == "C"
	})
}

func identifierAt(fset *token.FileSet, file *ast.File, line, column int) *ast.Ident {
	var found *ast.Ident
	ast.Inspect(file, func(node ast.Node) bool {
		if found == nil {
			if id, ok := node.(*ast.Ident); ok {
				pos := fset.PositionFor(id.Pos(), false)
				if pos.Line == line && pos.Column <= column && column-pos.Column < len(id.Name) {
					found = id
				}
			}
		}
		return found == nil
	})
	return found
}

func resolve(fset *token.FileSet, id *ast.Ident, files []*ast.File, partial bool) (string, []string, error) {
	info := &types.Info{Defs: make(map[*ast.Ident]types.Object), Uses: make(map[*ast.Ident]types.Object)}
	cfg := types.Config{
		Sizes: types.SizesFor("gc", build.Default.GOARCH),
		Error: func(error) { partial = true },
	}
	pkg, err := cfg.Check("review.local", fset, files, info)
	partial = partial || err != nil
	status := "same package directory"
	if partial {
		status += " · partial: some source or types could not be checked; imports are not loaded"
	}
	target := origin(info.ObjectOf(id))
	if target == nil || target.Pkg() != pkg || !target.Pos().IsValid() {
		return "", nil, fmt.Errorf("no local declaration resolved for identifier (%s)", status)
	}
	var positions []token.Position
	for use, object := range info.Uses {
		if origin(object) == target {
			positions = append(positions, fset.PositionFor(use.Pos(), false))
		}
	}
	slices.SortFunc(positions, func(a, b token.Position) int {
		if order := cmp.Compare(a.Filename, b.Filename); order != 0 {
			return order
		}
		return cmp.Compare(a.Offset, b.Offset)
	})
	rows := make([]string, 0, len(positions))
	for _, pos := range positions {
		rows = append(rows, location(pos))
	}
	header := fmt.Sprintf("[%s · %s · %d references]\nDeclaration: %s", Name, status, len(rows), location(fset.PositionFor(target.Pos(), false)))
	return header, rows, nil
}

func origin(object types.Object) types.Object {
	switch o := object.(type) {
	case *types.Func:
		return o.Origin()
	case *types.Var:
		return o.Origin()
	default:
		return object
	}
}

func location(pos token.Position) string {
	return fmt.Sprintf("%s:%d:%d", displayPath(pos.Filename), pos.Line, pos.Column)
}
