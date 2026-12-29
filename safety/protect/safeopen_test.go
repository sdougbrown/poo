package protect_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sdougbrown/poo/safety/protect"
)

func TestOpenCheckedReturnsTheOpenedRealPath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(file, []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("writing: %v", err)
	}
	want := protect.Resolve(file)
	var gotGiven, gotReal string
	f, real, err := protect.OpenChecked(file, func(given, real string) error {
		gotGiven, gotReal = given, real
		return nil
	})
	if err != nil {
		t.Fatalf("OpenChecked: %v", err)
	}
	f.Close()
	if gotGiven != file {
		t.Errorf("verify given = %q, want %q", gotGiven, file)
	}
	if gotReal != real || real != want {
		t.Errorf("opened real = %q, verify real = %q, want %q", real, gotReal, want)
	}
}

func TestOpenCheckedRefusesASymlinkToAProtectedFile(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o644); err != nil {
		t.Fatalf("writing secret: %v", err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	set, err := protect.Compile([]string{secret})
	if err != nil {
		t.Fatalf("compiling: %v", err)
	}
	gate := protect.Gate{Protected: set}
	f, _, err := protect.OpenChecked(link, gate.Verify)
	if err == nil {
		f.Close()
		t.Fatal("the protected symlink was opened")
	}
	if !errors.Is(err, protect.ErrProtected) {
		t.Errorf("err = %v, want ErrProtected", err)
	}
}

func TestOpenParentCheckedRefusesASwappedParentDir(t *testing.T) {
	dir := t.TempDir()
	vault := filepath.Join(dir, "vault")
	sub := filepath.Join(dir, "sub")
	for _, d := range []string{vault, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("making %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(vault, "a.txt"), []byte("secret\n"), 0o644); err != nil {
		t.Fatalf("writing vault file: %v", err)
	}
	set, err := protect.Compile([]string{vault})
	if err != nil {
		t.Fatalf("compiling: %v", err)
	}
	gate := protect.Gate{Protected: set}
	if err := os.Rename(sub, filepath.Join(dir, "sub-old")); err != nil {
		t.Fatalf("renaming sub: %v", err)
	}
	if err := os.Symlink(vault, sub); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	d, _, err := protect.OpenParentChecked(filepath.Join(sub, "a.txt"), false, gate.Verify)
	if err == nil {
		d.Close()
		t.Fatal("the swapped parent directory was accepted")
	}
	if !errors.Is(err, protect.ErrProtected) {
		t.Errorf("err = %v, want ErrProtected", err)
	}
}

func TestPinnedDirKeepsOperatingOnTheOpenedDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		// NTFS refuses to rename a directory while a process holds an open
		// directory handle, and os.OpenRoot pins the directory open.
		t.Skip("Windows does not rename a directory held open by os.OpenRoot")
	}
	dir := t.TempDir()
	vault := filepath.Join(dir, "vault")
	other := filepath.Join(dir, "other")
	for _, d := range []string{vault, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("making %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(vault, "a.txt"), []byte("protected\n"), 0o644); err != nil {
		t.Fatalf("writing vault file: %v", err)
	}
	// Pin other through OpenParentChecked, then move it aside and replace the
	// path with a symlink to vault. Operations through d must stay in the
	// originally opened directory and leave vault untouched.
	d, base, err := protect.OpenParentChecked(filepath.Join(other, "a.txt"), false, nil)
	if err != nil {
		t.Fatalf("OpenParentChecked: %v", err)
	}
	defer d.Close()
	if base != "a.txt" {
		t.Fatalf("base = %q, want a.txt", base)
	}
	if err := os.Rename(other, filepath.Join(dir, "other-old")); err != nil {
		t.Fatalf("renaming other: %v", err)
	}
	if err := os.Symlink(vault, other); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	f, temp, err := d.CreateTemp(".poo-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	if _, err := f.WriteString("new\n"); err != nil {
		t.Fatalf("writing temp: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("closing temp: %v", err)
	}
	if err := d.Rename(temp, base); err != nil {
		t.Fatalf("renaming: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "other-old", "a.txt")); err != nil || string(got) != "new\n" {
		t.Errorf("the pinned dir file = %q (err=%v), want new", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(vault, "a.txt")); err != nil || string(got) != "protected\n" {
		t.Errorf("the vault file = %q (err=%v), want protected", got, err)
	}
}
