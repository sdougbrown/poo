// Package fileio holds the writing machinery poo's file tools share.
//
// A tool reserves a path before it writes and releases it after, so two
// calls in one process cannot hold the same file. The write itself goes
// through a temporary file and a rename, so a crash or a full disk
// leaves the old file in place rather than a partial one.
package fileio

import (
	"os"
	"path/filepath"
	"sync"

	"github.com/sdougbrown/poo/safety/protect"
)

// Defaults for the tools that write files.
const (
	// FileMode is the mode a created file gets.
	FileMode = 0o644
	// DirMode is the mode a created directory gets.
	DirMode = 0o755
)

// reservations holds each path a call is writing, from its reserve to
// its release. It covers this process's file tools, not writes by other
// programs.
var reservations sync.Map

// Reserve marks a path as held, and reports whether the call may go on:
// a false return means another call holds the path.
func Reserve(path string) bool {
	_, busy := reservations.LoadOrStore(path, struct{}{})
	return !busy
}

// Release frees a path a Reserve held.
func Release(path string) {
	reservations.Delete(path)
}

// Resolve returns the path a call works on. A leading "~" or "~/" is expanded
// to the user's home directory, and a relative path is taken from the working
// directory of the run.
func Resolve(path, workingDir string) (string, error) {
	expanded, err := protect.ExpandHome(path)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(expanded) {
		return filepath.Clean(expanded), nil
	}
	return filepath.Join(workingDir, expanded), nil
}

// Write creates a new file with content, making the directories the
// path needs.
func Write(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, DirMode); err != nil {
		return err
	}
	return WriteAtomic(path, content, FileMode)
}

// WriteAtomic writes a file through a temporary file and a rename in the
// same directory, so a crash or a full disk leaves the old file in place
// rather than a partial one. The mode is the file's own.
func WriteAtomic(path, content string, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".poo-write-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	cleanup := func() {
		f.Close()
		os.Remove(temp)
	}
	if err := writeTemp(f, content, mode); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(temp)
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		os.Remove(temp)
		return err
	}
	return nil
}

// Delete removes the file at a path the call has reserved. The
// reservation is the caller's, the same as a write's.
func Delete(path string) error {
	return os.Remove(path)
}

// Staged is one file a multi-file write has built but not renamed.
type Staged struct {
	// Path is the file the rename will land on.
	Path string
	// Temp is the built file beside it.
	Temp string
	// Delete marks the file the commit removes instead of renaming.
	Delete bool
}

// Stage builds a temp file holding content beside its final path, with
// the mode set. The caller renames it in the commit; CloseStage cleans
// it up when the commit does not run. The reservation is the caller's.
func Stage(path, content string, mode os.FileMode) (Staged, error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".poo-write-*")
	if err != nil {
		return Staged{}, err
	}
	staged := Staged{Path: path, Temp: f.Name()}
	if err := writeTemp(f, content, mode); err != nil {
		f.Close()
		os.Remove(staged.Temp)
		return Staged{}, err
	}
	if err := f.Close(); err != nil {
		os.Remove(staged.Temp)
		return Staged{}, err
	}
	return staged, nil
}

// writeTemp writes the content and sets the mode on an open temp file.
func writeTemp(f *os.File, content string, mode os.FileMode) error {
	if _, err := f.WriteString(content); err != nil {
		return err
	}
	return f.Chmod(mode)
}

// CommitStage renames one staged file onto its path.
func CommitStage(st Staged) error {
	return os.Rename(st.Temp, st.Path)
}

// CloseStage removes one staged file's temp. A commit that fails calls
// it for every stage it did not rename.
func CloseStage(st Staged) {
	os.Remove(st.Temp)
}
