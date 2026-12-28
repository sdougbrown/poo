package codemode_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/codemode"
	"github.com/sdougbrown/poo/ext/codemode/quickjs"
	"github.com/sdougbrown/poo/ext/codemode/starlark"
)

func TestCodemodeStoreParity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine codemode.Engine
		code   func(quickjs, starlark string) string
	}{
		{"quickjs", quickjs.New(), func(js, _ string) string { return js }},
		{"starlark", starlark.New(), func(_, star string) string { return star }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(t *testing.T, script string, store map[string]json.RawMessage, scripts core.ScriptResolver) codemode.RunResult {
				t.Helper()
				res, err := tc.engine.Run(t.Context(), codemode.RunOptions{
					Script:  script,
					Store:   store,
					Scripts: scripts,
					Nested:  cannedNested{},
				})
				if err != nil {
					t.Fatalf("the run failed: %v", err)
				}
				return res
			}

			t.Run("staged values and net writes", func(t *testing.T) {
				initial := map[string]json.RawMessage{"seed": json.RawMessage(`1`)}
				res := run(t, tc.code(
					`const seed = load("seed");
const missing = load("missing");
store("next", seed + 1);
store("seed", undefined);
return [load("next"), missing === undefined];`,
					`seed = load_value("seed")
missing = load_value("missing")
store_value("next", seed + 1)
store_value("seed", None)
exit([load_value("next"), missing == None])`,
				), initial, nil)
				if string(res.Value) != `[2,true]` {
					t.Fatalf("value = %s, want [2,true]", res.Value)
				}
				if res.StoreWrites == nil || len(res.StoreWrites.Set) != 1 || string(res.StoreWrites.Set["next"]) != "2" {
					t.Fatalf("writes = %+v, want next = 2", res.StoreWrites)
				}
				if len(res.StoreWrites.Delete) != 1 || res.StoreWrites.Delete[0] != "seed" {
					t.Fatalf("deletes = %v, want [seed]", res.StoreWrites.Delete)
				}
				if string(initial["seed"]) != "1" {
					t.Fatalf("the run mutated the caller's snapshot: %v", initial)
				}
			})

			t.Run("saved scripts share the run's store", func(t *testing.T) {
				bump := tc.code(
					`const current = load("count");
store("count", (current === undefined ? 0 : current) + 1);
return load("count");`,
					`count = load_value("count")
store_value("count", (0 if count == None else count) + 1)
exit(load_value("count"))`,
				)
				scripts := savedSources{"bump": bump}
				res := run(t, tc.code(
					`store("count", 10);
return scripts.call("bump");`,
					`store_value("count", 10)
exit(call_script("bump"))`,
				), nil, scripts)
				if string(res.Value) != `11` {
					t.Fatalf("value = %s, want 11", res.Value)
				}
				if res.StoreWrites == nil || string(res.StoreWrites.Set["count"]) != "11" {
					t.Fatalf("writes = %+v, want count = 11", res.StoreWrites)
				}
			})

			t.Run("failed runs report no writes", func(t *testing.T) {
				res, err := tc.engine.Run(t.Context(), codemode.RunOptions{
					Script: tc.code(
						`store("x", 1); throw new Error("boom");`,
						`store_value("x", 1)
fail("boom")`,
					),
					Nested: cannedNested{},
				})
				if err == nil || !strings.Contains(err.Error(), "boom") {
					t.Fatalf("error = %v, want boom", err)
				}
				if res.StoreWrites != nil {
					t.Fatalf("writes = %+v, want nil", res.StoreWrites)
				}
			})

			for _, c := range []struct {
				name, script, failure string
			}{
				{
					"empty key",
					tc.code(`store("", 1);`, `store_value("", 1)`),
					"non-empty string",
				},
				{
					"non JSON value",
					tc.code(`store("x", () => 1);`, `store_value("x", {"f": print})`),
					"",
				},
				{
					"value cap",
					tc.code(`store("x", "x".repeat(262143));`, `store_value("x", "x" * 262143)`),
					"over the 262144 byte limit",
				},
				{
					"total cap",
					tc.code(`for (let i = 0; i < 5; i++) store("k" + i, "x".repeat(210000));`, `for i in range(5):
    store_value("k%d" % i, "x" * 210000)`),
					"over the 1048576 byte limit",
				},
			} {
				t.Run(c.name, func(t *testing.T) {
					_, err := tc.engine.Run(t.Context(), codemode.RunOptions{Script: c.script, Nested: cannedNested{}})
					if err == nil || !strings.Contains(err.Error(), c.failure) {
						t.Fatalf("error = %v, want %q", err, c.failure)
					}
				})
			}
		})
	}
}
