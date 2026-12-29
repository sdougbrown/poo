//go:build unix

package session

import "os"

// syncDir puts a directory's entries on disk.
//
// A rename is only durable when the directory that holds it is synced.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
