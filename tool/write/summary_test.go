package write_test

import (
	"os"
	"path/filepath"
	"testing"
)

// TestACreateReportsLineAndByteCounts covers the created result's counts
// across empty, single-line, and multi-line content, with singular units.
func TestACreateReportsLineAndByteCounts(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{name: "empty", content: "", want: "created a.txt (0 lines, 0 bytes)"},
		{name: "one line one byte", content: "x", want: "created a.txt (1 line, 1 byte)"},
		{name: "one line trailing newline", content: "hello\n", want: "created a.txt (1 line, 6 bytes)"},
		{name: "two lines trailing newline", content: "a\nb\n", want: "created a.txt (2 lines, 4 bytes)"},
		{name: "two lines no trailing newline", content: "a\nb", want: "created a.txt (2 lines, 3 bytes)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			res := call(t, map[string]any{"path": "a.txt", "content": tc.content}, dir, nil)
			if res.IsError {
				t.Fatalf("the create failed: %s", res.Text)
			}
			if res.Text != tc.want {
				t.Errorf("the result is %q, want %q", res.Text, tc.want)
			}
		})
	}
}

// TestAnOverwriteReportsLineAndByteCounts covers the overwrite result's
// counts, with singular units.
func TestAnOverwriteReportsLineAndByteCounts(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{name: "empty", content: "", want: "wrote a.txt (0 lines, 0 bytes)"},
		{name: "one line one byte", content: "y", want: "wrote a.txt (1 line, 1 byte)"},
		{name: "two lines", content: "a\nb\n", want: "wrote a.txt (2 lines, 4 bytes)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("old content\n"), 0o644); err != nil {
				t.Fatalf("preparing: %v", err)
			}
			res := call(t, map[string]any{"path": "a.txt", "content": tc.content}, dir, nil)
			if res.IsError {
				t.Fatalf("the overwrite failed: %s", res.Text)
			}
			if res.Text != tc.want {
				t.Errorf("the result is %q, want %q", res.Text, tc.want)
			}
		})
	}
}
