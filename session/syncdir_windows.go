//go:build windows

package session

// syncDir puts a directory's entries on disk.
//
// Windows has no directory sync through os.File: each file is synced
// before it is renamed into place, and the rename replaces the old entry
// atomically.
func syncDir(string) error { return nil }
