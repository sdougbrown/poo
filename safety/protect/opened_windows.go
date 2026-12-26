//go:build windows

package protect

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32                      = syscall.NewLazyDLL("kernel32.dll")
	procGetFinalPathNameByHandleW = kernel32.NewProc("GetFinalPathNameByHandleW")
)

// openedPath returns the real path of the file or directory f refers to.
//
// GetFinalPathNameByHandle names the final path of the opened handle, so it
// names what the descriptor will actually read or write.
func openedPath(f *os.File) (string, error) {
	size := 260
	for {
		buf := make([]uint16, size)
		n, _, err := procGetFinalPathNameByHandleW.Call(
			f.Fd(),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(size),
			0,
		)
		if n == 0 {
			return "", fmt.Errorf("protect: resolving the opened file: %v", err)
		}
		if int(n) < size {
			return filepath.Clean(cleanWindowsPath(syscall.UTF16ToString(buf[:n]))), nil
		}
		size = int(n) + 1
	}
}

func cleanWindowsPath(p string) string {
	switch {
	case strings.HasPrefix(p, `\\?\UNC\`):
		return `\\` + p[len(`\\?\UNC\`):]
	case strings.HasPrefix(p, `\\?\`):
		return p[len(`\\?\`):]
	default:
		return p
	}
}
