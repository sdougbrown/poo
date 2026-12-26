package protect

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// Verifier decides whether an opened path is allowed. given is the path the
// operation asked for and real is the real path of the opened descriptor.
type Verifier func(given, real string) error

// Sentinel failures a Verifier reports. A tool can test them with errors.Is
// to tell a protected path from one outside its boundary.
var (
	// ErrProtected reports a path matched by the protected-path globs.
	ErrProtected = errors.New("path is protected by configuration")
	// ErrOutside reports a path outside the tool's boundary.
	ErrOutside = errors.New("path is outside the working directory")
)

// Gate is the Call-time verifier the file tools share: every path an
// operation opens or writes is resolved and checked against the protected
// globs, and against Reachable when the tool is restricted.
type Gate struct {
	// Protected is the compiled protected-path set. A nil set matches
	// nothing.
	Protected *Set
	// Reachable reports whether a resolved path is inside the tool's
	// allowed roots. Nil means the tool is unrestricted.
	Reachable func(resolved string) bool
}

// Verify checks both spellings of a path: the path the operation named and
// the real path of the descriptor it opened.
func (g Gate) Verify(given, real string) error {
	resolvedGiven, guarded := g.Protected.Check(given)
	if guarded {
		return fmt.Errorf("%w: %s", ErrProtected, given)
	}
	return g.VerifyResolved(given, resolvedGiven, real)
}

// VerifyResolved checks a path whose given spelling has already been resolved
// against the protected set and allowed roots, alongside the descriptor's
// already-resolved real path.
func (g Gate) VerifyResolved(given, resolvedGiven, real string) error {
	realClean := absPath(real)
	if g.Protected != nil && len(g.Protected.patterns) > 0 {
		if g.Protected.match(absPath(given), resolvedGiven) || (realClean != resolvedGiven && g.Protected.match(realClean, realClean)) {
			return fmt.Errorf("%w: %s", ErrProtected, given)
		}
	}
	if g.Reachable != nil {
		if !g.Reachable(resolvedGiven) || (realClean != resolvedGiven && !g.Reachable(realClean)) {
			return fmt.Errorf("%w: %s", ErrOutside, given)
		}
	}
	return nil
}

// OpenChecked opens path read-only, resolves the real path of the opened
// descriptor, and runs verify on the path as given and the descriptor's real
// path. The returned *os.File is the descriptor that was verified; the
// caller reads it directly and never reopens the path.
func OpenChecked(path string, verify Verifier) (*os.File, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	real, err := openedPath(f)
	if err != nil {
		f.Close()
		return nil, "", err
	}
	if verify != nil {
		if err := verify(path, real); err != nil {
			f.Close()
			return nil, "", err
		}
	}
	return f, real, nil
}

// Dir is a directory pinned by an open descriptor. Operations on a Dir stay
// in that directory, so a path component swapped after opening cannot
// redirect them. real is the descriptor's real path.
type Dir struct {
	root *os.Root
	real string
}

// Real returns the opened directory's real path.
func (d *Dir) Real() string { return d.real }

// Close releases the directory descriptor.
func (d *Dir) Close() error {
	if d == nil || d.root == nil {
		return nil
	}
	return d.root.Close()
}

// OpenChecked opens name inside the pinned directory, resolves the opened
// descriptor's real path, and runs verify on both spellings.
func (d *Dir) OpenChecked(name string, verify Verifier) (*os.File, string, error) {
	f, err := d.root.Open(name)
	if err != nil {
		return nil, "", err
	}
	real, err := openedPath(f)
	if err != nil {
		f.Close()
		return nil, "", err
	}
	if verify != nil {
		given := filepath.Join(d.real, name)
		if err := verify(given, real); err != nil {
			f.Close()
			return nil, "", err
		}
	}
	return f, real, nil
}

// Lstat reports the entry at name inside the pinned directory without
// following a final symlink.
func (d *Dir) Lstat(name string) (os.FileInfo, error) {
	return d.root.Lstat(name)
}

// CreateTemp creates a new temporary file inside the pinned directory with a
// name matching pattern, where "*" stands for a random suffix. The file is
// opened exclusively, so a planted symlink or existing entry is refused. It
// returns the open file and its base name inside the directory.
func (d *Dir) CreateTemp(pattern string) (*os.File, string, error) {
	prefix, suffix := pattern, ""
	if i := strings.LastIndex(pattern, "*"); i >= 0 {
		prefix, suffix = pattern[:i], pattern[i+1:]
	}
	for range 10000 {
		name := prefix + tempSuffix() + suffix
		f, err := d.root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, name, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("protect: could not create a temporary file in %s", d.real)
}

// Rename renames oldname to newname inside the pinned directory. A symlink at
// newname is replaced rather than followed.
func (d *Dir) Rename(oldname, newname string) error {
	return d.root.Rename(oldname, newname)
}

// Remove removes name inside the pinned directory. A symlink is removed
// itself rather than followed.
func (d *Dir) Remove(name string) error {
	return d.root.Remove(name)
}

func rootReal(root *os.Root) (string, error) {
	f, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer f.Close()
	return openedPath(f)
}

// OpenDirChecked opens dir as a pinned directory, resolves its descriptor's
// real path, and verifies it.
func OpenDirChecked(dir string, verify Verifier) (*Dir, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	real, err := rootReal(root)
	if err != nil {
		root.Close()
		return nil, err
	}
	if verify != nil {
		if err := verify(dir, real); err != nil {
			root.Close()
			return nil, err
		}
	}
	return &Dir{root: root, real: filepath.Clean(real)}, nil
}

// OpenParentChecked opens the directory that holds target, creating missing
// directories when create is true. The parent directory is pinned by its
// descriptor and verified together with the target path. The returned Dir
// and base name let a write stay on that directory even if the path is
// swapped afterwards.
func OpenParentChecked(target string, create bool, verify Verifier) (*Dir, string, error) {
	abs, err := filepath.Abs(target)
	if err != nil {
		return nil, "", err
	}
	abs = filepath.Clean(abs)
	dir, base := filepath.Split(abs)
	dir = filepath.Clean(dir)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return nil, "", fmt.Errorf("protect: %s does not name a file", target)
	}

	var d *Dir
	if !create {
		d, err = OpenDirChecked(dir, verify)
		if err != nil {
			return nil, "", err
		}
	} else {
		var missing []string
		cur := dir
		for {
			opened, oerr := OpenDirChecked(cur, verify)
			if oerr == nil {
				d = opened
				break
			}
			if !errors.Is(oerr, os.ErrNotExist) {
				return nil, "", oerr
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				return nil, "", oerr
			}
			missing = append(missing, filepath.Base(cur))
			cur = parent
		}
		for i := len(missing) - 1; i >= 0; i-- {
			if err := ensureChildDir(d, missing[i], verify); err != nil {
				d.Close()
				return nil, "", err
			}
		}
	}

	if verify != nil {
		if err := verify(abs, filepath.Join(d.real, base)); err != nil {
			d.Close()
			return nil, "", err
		}
	}
	return d, base, nil
}

// ensureChildDir descends into comp under d, creating it when it is missing.
// A symlink or non-directory appearing where a missing component is expected
// is refused rather than followed.
func ensureChildDir(d *Dir, comp string, verify Verifier) error {
	info, err := d.root.Lstat(comp)
	if errors.Is(err, os.ErrNotExist) {
		if merr := d.root.Mkdir(comp, 0o755); merr != nil && !errors.Is(merr, os.ErrExist) {
			return merr
		}
		info, err = d.root.Lstat(comp)
	}
	if err != nil {
		return err
	}
	given := filepath.Join(d.real, comp)
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("protect: %s is a symbolic link", given)
	}
	if !info.IsDir() {
		return fmt.Errorf("protect: %s is not a directory", given)
	}
	child, err := d.root.OpenRoot(comp)
	if err != nil {
		return err
	}
	childReal, err := rootReal(child)
	if err != nil {
		child.Close()
		return err
	}
	if verify != nil {
		if err := verify(given, childReal); err != nil {
			child.Close()
			return err
		}
	}
	d.root.Close()
	d.root = child
	d.real = filepath.Clean(childReal)
	return nil
}

var tempSeq atomic.Uint64

func tempSuffix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%d-%d", os.Getpid(), tempSeq.Add(1))
}
