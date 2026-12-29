package server_test

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestRootIndexIndependentWriters(t *testing.T) {
	opts := sharedOptions(t)
	b, c := startShared(t, opts), startShared(t, opts)
	for name, s := range map[string]*server.Server{"beta": b, "gamma": c} {
		sess, info, err := s.Create(t.Context(), protocol.CreateParams{WorkingDir: repo(t, name)}, wire.FactoryEnv{})
		if err != nil {
			t.Fatal(err)
		}
		releaseOpening(t, sess, info)
	}
	page, err := startShared(t, opts).ListSessions(t.Context(), protocol.ListParams{Limit: 10})
	if err != nil || len(page.Sessions) != 2 {
		t.Fatalf("want both roots: %v %v", page, err)
	}
}

func TestRootIndexConcurrentRestartAndPagination(t *testing.T) {
	opts := sharedOptions(t)
	s := startShared(t, opts)
	dirs := []string{opts.WorkingDir, repo(t, "beta"), repo(t, "gamma"), repo(t, "delta")}
	ids := make([]string, len(dirs))
	var wg sync.WaitGroup
	for i, dir := range dirs {
		wg.Go(func() {
			sess, info, err := s.Create(t.Context(), protocol.CreateParams{WorkingDir: dir}, wire.FactoryEnv{})
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = sess.ID()
			releaseOpening(t, sess, info)
		})
	}
	wg.Wait()
	for path, mode := range map[string]os.FileMode{opts.RootIndexPath: 0600, filepath.Dir(opts.RootIndexPath): 0700} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && st.Mode().Perm() != mode {
			t.Errorf("%s: %v", path, st.Mode())
		}
	}
	missing := filepath.Join(dirs[3], "sessions")
	if err := os.Rename(missing, missing+"-old"); err != nil {
		t.Fatal(err)
	}
	s = startShared(t, opts)
	ids = ids[:3]
	slices.Sort(ids)
	slices.Reverse(ids)
	before := ""
	for i, id := range ids {
		page, err := s.ListSessions(t.Context(), protocol.ListParams{Limit: 1, Before: before})
		if err != nil || len(page.Sessions) != 1 || page.Sessions[0].SessionID != id || page.HasMore != (i < 2) {
			t.Fatalf("page %d want %s: %v %v", i, id, page, err)
		}
		before = id
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing root recreated: %v", err)
	}
}

func TestRootIndexFailureReleasesOpening(t *testing.T) {
	opts := sharedOptions(t)
	s := startShared(t, opts)
	b := repo(t, "beta")
	projectFile(t, filepath.Dir(opts.RootIndexPath), "block mkdir")
	if _, _, err := s.Create(t.Context(), protocol.CreateParams{WorkingDir: b}, wire.FactoryEnv{}); err == nil {
		t.Fatal("accepted unwritable index")
	}
	if err := os.Remove(filepath.Dir(opts.RootIndexPath)); err != nil {
		t.Fatal(err)
	}
	records, err := os.ReadDir(filepath.Join(b, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range records {
		if filepath.Ext(entry.Name()) != ".jsonl" {
			continue
		}
		id := entry.Name()[:len(entry.Name())-len(".jsonl")]
		if s.RegistryFor(id) != s.Registry() {
			t.Fatal("failed opening remained bound")
		}
		loaded, info, err := s.Load(t.Context(), protocol.LoadParams{SessionID: id, SessionDir: filepath.Join(b, "sessions")}, wire.FactoryEnv{})
		if err != nil {
			t.Fatal(err)
		}
		releaseOpening(t, loaded, info)
		return
	}
	t.Fatal("no session log")
}
