//go:build windows

package pootest

import (
	"syscall"
)

var (
	kernel32                = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess         = kernel32.NewProc("OpenProcess")
	procWaitForSingleObject = kernel32.NewProc("WaitForSingleObject")
	procCloseHandle         = kernel32.NewProc("CloseHandle")
)

// The OpenProcess access right, the WaitForSingleObject results, and the
// error OpenProcess returns for a pid that does not exist.
const (
	processSynchronize    = 0x00100000
	waitObject0           = 0x00000000
	waitTimeout           = 0x00000102
	errorInvalidParameter = syscall.Errno(87)
)

// processAlive reports whether a process with the pid exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, _, err := procOpenProcess.Call(
		processSynchronize,
		0,
		uintptr(uint32(pid)),
	)
	if handle == 0 {
		// A pid that names no process is gone; any other open failure
		// (access denied) leaves the process running.
		return err != errorInvalidParameter
	}
	defer procCloseHandle.Call(handle)
	wait, _, _ := procWaitForSingleObject.Call(handle, 0)
	switch wait {
	case waitObject0:
		return false
	case waitTimeout:
		return true
	default:
		return true
	}
}
