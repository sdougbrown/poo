package codemode_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/codemode"
	toolcodemode "github.com/sdougbrown/poo/tool/codemode"
)

type fakeStore struct {
	snapshot map[string]json.RawMessage
	commits  []core.CodemodeStoreWrites
	err      error
}

func (f *fakeStore) SnapshotStore() map[string]json.RawMessage { return f.snapshot }

func (f *fakeStore) CommitStore(writes core.CodemodeStoreWrites) error {
	f.commits = append(f.commits, writes)
	return f.err
}

func TestCodemodeToolSnapshotsAndCommitsTheStore(t *testing.T) {
	engine := &fakeEngine{result: codemode.RunResult{
		Value:       json.RawMessage(`2`),
		StoreWrites: &core.CodemodeStoreWrites{Set: map[string]json.RawMessage{"next": json.RawMessage(`2`)}},
	}}
	store := &fakeStore{snapshot: map[string]json.RawMessage{"seed": json.RawMessage(`1`)}}
	e := env(noopNested{}, core.ToolSettings{})
	e.CodemodeStore = store
	res, err := toolcodemode.New(engine).Call(context.Background(), prepare(t, `store("next", load("seed") + 1)`), e)
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if res.IsError {
		t.Fatalf("the result is an error: %s", res.Text)
	}
	if string(engine.opts.Store["seed"]) != "1" {
		t.Errorf("engine store snapshot = %v, want seed = 1", engine.opts.Store)
	}
	if len(store.commits) != 1 || string(store.commits[0].Set["next"]) != "2" {
		t.Errorf("commits = %+v, want next = 2", store.commits)
	}
}

func TestCodemodeToolDoesNotCommitAFailedRun(t *testing.T) {
	engine := &fakeEngine{
		result: codemode.RunResult{StoreWrites: &core.CodemodeStoreWrites{Set: map[string]json.RawMessage{"x": json.RawMessage(`1`)}}},
		err:    errors.New("boom"),
	}
	store := &fakeStore{}
	e := env(noopNested{}, core.ToolSettings{})
	e.CodemodeStore = store
	res, err := toolcodemode.New(engine).Call(context.Background(), prepare(t, `store("x", 1)`), e)
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if !res.IsError || len(store.commits) != 0 {
		t.Fatalf("failed result = %+v, commits = %+v", res, store.commits)
	}
}

func TestCodemodeToolReportsAStoreCommitFailure(t *testing.T) {
	engine := &fakeEngine{result: codemode.RunResult{
		StoreWrites: &core.CodemodeStoreWrites{Set: map[string]json.RawMessage{"x": json.RawMessage(`1`)}},
	}}
	store := &fakeStore{err: errors.New("store full")}
	e := env(noopNested{}, core.ToolSettings{})
	e.CodemodeStore = store
	res, err := toolcodemode.New(engine).Call(context.Background(), prepare(t, `store("x", 1)`), e)
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Text, "saving the codemode store: store full") {
		t.Fatalf("result = %+v, want a store commit error", res)
	}
}
