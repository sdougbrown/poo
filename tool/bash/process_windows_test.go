//go:build windows

package bash_test

import (
	"errors"
	"os"
	"syscall"
)

const (
	processQueryLimitedInformation = 0x1000
	stillActive                    = 259
)

// processAlive reports whether a pid names a live process.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(handle)
	var code uint32
	if err := syscall.GetExitCodeProcess(handle, &code); err != nil {
		return false
	}
	return code == stillActive
}

// killProcess terminates a pid the test started.
func killProcess(pid int) error {
	if pid <= 0 {
		return nil
	}
	handle, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(handle)
	return syscall.TerminateProcess(handle, 1)
}

// makeFIFO reports that named pipes are not available on Windows.
func makeFIFO(string) error { return errors.New("named pipes are not available on Windows") }

// lockFileNonBlocking reports that flock is not available on Windows.
func lockFileNonBlocking(*os.File) error { return errors.New("flock is not available on Windows") }

// isWouldBlock is false: no lock attempt reports a held lock on Windows.
func isWouldBlock(error) bool { return false }
