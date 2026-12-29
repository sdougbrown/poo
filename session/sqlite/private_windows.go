//go:build windows

package sqlite

import (
	"fmt"
	"syscall"
)

// makePrivate creates or narrows one private file.
//
// The file is opened with FILE_FLAG_OPEN_REPARSE_POINT and its handle is
// inspected before it is closed, so a reparse point, link or directory is
// refused without a window between a path check and the open. Windows
// access is governed by the inherited ACL rather than POSIX permission
// bits.
func makePrivate(p string) error {
	if beforePrivateOpen != nil {
		beforePrivateOpen(p)
	}
	name, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	handle, err := syscall.CreateFile(
		name,
		syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL|syscall.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(handle, &info); err != nil {
		syscall.CloseHandle(handle)
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	if info.FileAttributes&(syscall.FILE_ATTRIBUTE_REPARSE_POINT|syscall.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		syscall.CloseHandle(handle)
		return fmt.Errorf("session/sqlite: making %s private: it is not a regular file", p)
	}
	if err := syscall.CloseHandle(handle); err != nil {
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	return nil
}
