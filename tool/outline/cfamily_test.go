package outline_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
)

func TestOutlineFindsCFunctionsAcrossPreprocessorBranches(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "bindings.c", `#if FAST
int *fast_slot(int key) { return hidden_body(key); }
#else
int slow_slot(int key);
#endif
int (*callback_slot)(int key);
int init_slots(void), close_slot(int key);
int (*factory(void))(int key);
typedef int (*handler_type)(int key);
`)
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"bindings.c"}`)
	if got.IsError || strings.Contains(got.Text, "partial") || strings.Contains(got.Text, "callback_slot") || strings.Contains(got.Text, "hidden_body") {
		t.Fatalf("unexpected C outline: %q", got.Text)
	}
	_, rows, _ := strings.Cut(got.Text, "\n")
	want := "2-2 function fast_slot(int key)\n4-4 prototype slow_slot(int key)\n7-7 prototype init_slots(void)\n7-7 prototype close_slot(int key)\n8-8 prototype factory(void)\n9-9 type handler_type"
	if rows != want {
		t.Fatalf("got rows %q, want %q", rows, want)
	}
}

func TestOutlineFindsCPPTemplatesAndQualifiedMethods(t *testing.T) {
	const text = `namespace app {
template <class T>
struct Cache {
  void close() noexcept;
};
}
void app::Store::flush() { hidden_body(); }
extern "C"
int reset(void);
`
	const want = "1-6 namespace app\n  2-5 struct Cache\n    4-4 method close()\n7-7 function app::Store::flush()\n8-9 prototype reset(void)"
	for _, name := range []string{"cache.hpp", "cache.C"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			source(t, dir, name, text)
			got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"`+name+`"}`)
			if got.IsError || strings.Contains(got.Text, "partial") || strings.Contains(got.Text, "hidden_body") {
				t.Fatalf("unexpected C++ outline: %q", got.Text)
			}
			_, rows, _ := strings.Cut(got.Text, "\n")
			if rows != want {
				t.Fatalf("got rows %q, want %q", rows, want)
			}
		})
	}
}

func TestOutlineCallsASignatureInsideATypeBodyAMethod(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "cache.cpp", "class Cache {\n public:\n  virtual ~Cache();\n  void close() noexcept;\n};\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"cache.cpp"}`)
	_, rows, _ := strings.Cut(got.Text, "\n")
	want := "1-5 class Cache\n  3-3 method ~Cache()\n  4-4 method close()"
	if got.IsError || rows != want {
		t.Fatalf("got rows %q, want %q", rows, want)
	}
}
