package outline_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
)

func TestOutlineFindsMakeTargetsWithRecipesAsWritten(t *testing.T) {
	const text = "all install: $(obj)\n\t@touch built\n\ncheck: test ; @echo checked\nmain.o: main.c\n\t$(CC) -o $@ $<\n"
	const want = "1-2 target all install: $(obj)\n4-4 target check: test\n5-6 target main.o: main.c"
	for _, name := range []string{"Makefile", "build.mk"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			source(t, dir, name, text)
			got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"`+name+`"}`)
			if got.IsError || strings.Contains(got.Text, "partial") || strings.Contains(got.Text, "touch") || strings.Contains(got.Text, "$(CC)") {
				t.Fatalf("unexpected Make outline: %q", got.Text)
			}
			_, rows, _ := strings.Cut(got.Text, "\n")
			if rows != want {
				t.Fatalf("got rows %q, want %q", rows, want)
			}
		})
	}
}
