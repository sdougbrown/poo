//go:build windows

package pootest

import (
	"syscall"
	"unsafe"
)

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess        = kernel32.NewProc("OpenProcess")
	procGetExitCodeProcess = kernel32.NewProc("GetExitCodeProcess")
	procCloseHandle        = kernel32.NewProc("CloseHandle")
)

// The OpenProcess access right, the exit code a running process reports,
// and the error OpenProcess returns for a pid that does not exist.
const (
	processQueryLimitedInformation = 0x1000
	stillActive                    = 259
	errorInvalidParameter          = syscall.Errno(87)
)

// processAlive reports whether a process with the pid exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, _, err := procOpenProcess.Call(
		processQueryLimitedInformation,
		0,
		uintptr(uint32(pid)),
	)
	if handle == 0 {
		// A pid that names no process is gone; any other open failure
		// (access denied) leaves the process running.
		return err != errorInvalidParameter
	}
	defer procCloseHandle.Call(handle)
	var code uint32
	ok, _, _ := procGetExitCodeProcess.Call(handle, uintptr(unsafe.Pointer(&code)))
	if ok == 0 {
		return true
	}
	return code == stillActive
}
