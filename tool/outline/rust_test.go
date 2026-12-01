package outline_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
)

func TestOutlineFindsRustImplAndExternPrototypesWithoutBodies(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "bridge.rs", "impl Handler {\n    fn close(&self) {\n        secret_body()\n    }\n}\n\nextern \"C\" {\n    fn flush(key: i32);\n}\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"bridge.rs"}`)
	if got.IsError || strings.Contains(got.Text, "partial") || strings.Contains(got.Text, "secret_body") {
		t.Fatalf("unexpected Rust outline: %q", got.Text)
	}
	_, rows, _ := strings.Cut(got.Text, "\n")
	want := "1-5 impl Handler\n  2-4 method close(&self)\n7-9 extern \"C\"\n  8-8 prototype flush(key: i32)"
	if rows != want {
		t.Fatalf("got rows %q, want %q", rows, want)
	}
}

func TestOutlineReturnsTheFunctionAttachedAtARustAttribute(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "bridge.rs", "#[no_mangle]\npub extern \"C\" fn reset() {}\nfn later() {}\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"bridge.rs","line":1}`)
	if got.IsError || !strings.Contains(got.Text, "reset") || strings.Contains(got.Text, "later") {
		t.Fatalf("want the #[no_mangle] function only, got %q", got.Text)
	}
}
