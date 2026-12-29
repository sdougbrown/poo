package configdir

import (
	"path/filepath"
	"testing"
)

// setTestHome sets both home environment variables so os.UserHomeDir reads
// the test's directory on Unix and Windows.
func setTestHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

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
		setTestHome(t, home)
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
		setTestHome(t, home)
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
