//go:build !windows

package protect

// Sync puts the pinned directory's entries on disk.
//
// The directory is opened through the pinned root, so a symlink swapped into
// the path cannot redirect the sync to another directory.
func (d *Dir) Sync() error {
	if d == nil || d.root == nil {
		return nil
	}
	f, err := d.root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
