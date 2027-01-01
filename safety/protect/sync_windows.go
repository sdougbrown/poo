//go:build windows

package protect

// Sync puts the pinned directory's entries on disk.
//
// Windows has no directory sync through os.File, so this is a no-op.
func (d *Dir) Sync() error { return nil }
