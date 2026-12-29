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

// TestPathRunsThroughFileParity pins the mirrored Windows file-as-ancestor
// helper shared by server and wire/conformance (which cannot share a helper
// package under internal/depcheck's wire/conformance import rule).
func TestPathRunsThroughFileParity(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	paths := []string{
		filepath.Join("server", "server.go"),
		filepath.Join("wire", "conformance", "conformance.go"),
	}
	var bodies []string
	for _, rel := range paths {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, filepath.Join(repoRoot, rel), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		var found string
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "pathRunsThroughFile" {
				continue
			}
			var buf bytes.Buffer
			if err := printer.Fprint(&buf, fset, fn); err != nil {
				t.Fatalf("format %s.pathRunsThroughFile: %v", rel, err)
			}
			found = buf.String()
			break
		}
		if found == "" {
			t.Fatalf("%s: pathRunsThroughFile not found", rel)
		}
		bodies = append(bodies, found)
	}
	if bodies[0] != bodies[1] {
		t.Fatalf("pathRunsThroughFile drifted between %s and %s:\n--- %s ---\n%s\n--- %s ---\n%s",
			paths[0], paths[1], paths[0], bodies[0], paths[1], bodies[1])
	}
}

// TestWindowsJobObjectParity pins the Win32 job-object constants and struct
// layouts mirrored between tool/bash and evals/harness.
func TestWindowsJobObjectParity(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	paths := []string{
		filepath.Join("tool", "bash", "proc_windows.go"),
		filepath.Join("evals", "harness", "proc_windows.go"),
	}
	wantConsts := map[string]string{
		"createNewProcessGroup":        "0x00000200",
		"processSetQuota":              "0x0100",
		"jobObjectExtendedLimitInfo":   "9",
		"jobObjectLimitKillOnJobClose": "0x2000",
	}
	wantTypes := []string{
		"jobObjectBasicLimitInformation",
		"ioCounters",
		"jobObjectExtendedLimitInformation",
	}
	typeBodies := make([]map[string]string, len(paths))
	for idx, rel := range paths {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, filepath.Join(repoRoot, rel), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		gotConsts := make(map[string]string)
		gotTypes := make(map[string]string)
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			switch gd.Tok {
			case token.CONST:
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
							t.Fatalf("format %s.%s: %v", rel, name.Name, err)
						}
						gotConsts[name.Name] = buf.String()
					}
				}
			case token.TYPE:
				for _, spec := range gd.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					var buf bytes.Buffer
					if err := printer.Fprint(&buf, fset, ts.Type); err != nil {
						t.Fatalf("format %s.%s: %v", rel, ts.Name.Name, err)
					}
					gotTypes[ts.Name.Name] = buf.String()
				}
			}
		}
		for name, want := range wantConsts {
			if gotConsts[name] != want {
				t.Errorf("%s: const %s = %q, want %q", rel, name, gotConsts[name], want)
			}
		}
		typeBodies[idx] = gotTypes
	}
	for _, name := range wantTypes {
		if typeBodies[0][name] == "" {
			t.Fatalf("%s: type %s not found", paths[0], name)
		}
		if typeBodies[0][name] != typeBodies[1][name] {
			t.Errorf("type %s drifted between %s and %s:\n--- %s ---\n%s\n--- %s ---\n%s",
				name, paths[0], paths[1], paths[0], typeBodies[0][name], paths[1], typeBodies[1][name])
		}
	}
}
