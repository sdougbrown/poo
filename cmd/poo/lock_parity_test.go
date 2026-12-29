package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"path/filepath"
	"testing"
)

// TestWindowsLockFileExParity pins the Win32 LockFileEx flags and held-lock
// contention errno constants across every package that carries its own
// stdlib-only Windows file-lock wrapper to respect internal/depcheck.
func TestWindowsLockFileExParity(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	sites := []struct {
		rel   string
		wants map[string]string
	}{
		{
			rel: filepath.Join("session", "flock_windows.go"),
			wants: map[string]string{
				"lockfileFailImmediately": "0x00000001",
				"lockfileExclusiveLock":   "0x00000002",
				"errorSharingViolation":   "syscall.Errno(32)",
				"errorLockViolation":      "syscall.Errno(33)",
			},
		},
		{
			rel: filepath.Join("cmd", "poo", "server_socket_windows.go"),
			wants: map[string]string{
				"lockfileFailImmediately": "0x00000001",
				"lockfileExclusiveLock":   "0x00000002",
				"errorSharingViolation":   "syscall.Errno(32)",
				"errorLockViolation":      "syscall.Errno(33)",
			},
		},
		{
			rel: filepath.Join("server", "rootindex_lock_windows.go"),
			wants: map[string]string{
				"lockfileFailImmediately": "0x00000001",
				"lockfileExclusiveLock":   "0x00000002",
				"errorSharingViolation":   "syscall.Errno(32)",
				"errorLockViolation":      "syscall.Errno(33)",
			},
		},
		{
			rel: filepath.Join("provider", "catalog", "discovery_lock_windows.go"),
			wants: map[string]string{
				"lockfileExclusiveLock": "0x00000002",
			},
		},
	}

	for _, site := range sites {
		path := filepath.Join(repoRoot, site.rel)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", site.rel, err)
		}
		got := make(map[string]string)
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					var buf bytes.Buffer
					if err := printer.Fprint(&buf, fset, vs.Values[i]); err != nil {
						t.Fatalf("format %s.%s: %v", site.rel, name.Name, err)
					}
					got[name.Name] = buf.String()
				}
			}
		}
		for name, want := range site.wants {
			if got[name] != want {
				t.Errorf("%s: const %s = %q, want %q", site.rel, name, got[name], want)
			}
		}
	}
}
