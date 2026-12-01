package outline_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
)

func TestOutlineFindsJavaScriptDeclarationsAndJSX(t *testing.T) {
	const text = "export const App = () => <main>Hidden markup</main>;\nfunction run(options) {\n  return hidden_body(options);\n}\nclass Store {\n  open() {}\n}\n"
	const want = "1-1 function App()\n2-4 function run(options)\n5-7 class Store\n  6-6 method open()"
	for _, name := range []string{"app.jsx", "app.mjs"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			source(t, dir, name, text)
			got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"`+name+`"}`)
			if got.IsError || strings.Contains(got.Text, "partial") || strings.Contains(got.Text, "Hidden markup") || strings.Contains(got.Text, "hidden_body") {
				t.Fatalf("unexpected JavaScript outline: %q", got.Text)
			}
			_, rows, _ := strings.Cut(got.Text, "\n")
			if rows != want {
				t.Fatalf("got rows %q, want %q", rows, want)
			}
		})
	}
}
