package configdir

import (
	"path/filepath"
	"testing"
)

func TestState(t *testing.T) {
	t.Run("uses absolute XDG_STATE_HOME", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", dir)
		got, err := State()
		if err != nil {
			t.Fatalf("State: %v", err)
		}
		want := filepath.Join(dir, "poo")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("ignores relative XDG_STATE_HOME", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_STATE_HOME", "relative/state")
		got, err := State()
		if err != nil {
			t.Fatalf("State: %v", err)
		}
		want := filepath.Join(home, ".local", "state", "poo")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("defaults under HOME when XDG_STATE_HOME is unset", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_STATE_HOME", "")
		got, err := State()
		if err != nil {
			t.Fatalf("State: %v", err)
		}
		want := filepath.Join(home, ".local", "state", "poo")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}
