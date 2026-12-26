//go:build darwin

package protect

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

const (
	// fcntl F_GETPATH asks for the path of an open descriptor.
	fGetPath = 0x32
	// maxPathLen is MAXPATHLEN on macOS.
	maxPathLen = 1024
)

// openedPath returns the real path of the file or directory f refers to.
//
// F_GETPATH on the opened descriptor returns the path the kernel bound to
// the vnode, so it names what the descriptor will actually read or write.
func openedPath(f *os.File) (string, error) {
	var buf [maxPathLen]byte
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), fGetPath, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return "", fmt.Errorf("protect: resolving the opened file: %w", errno)
	}
	if i := bytes.IndexByte(buf[:], 0); i >= 0 {
		if i == 0 {
			return "", fmt.Errorf("protect: resolving the opened file: empty path")
		}
		return filepath.Clean(string(buf[:i])), nil
	}
	return filepath.Clean(string(buf[:])), nil
}
