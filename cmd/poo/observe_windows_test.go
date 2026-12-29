//go:build windows

package main

import (
	"fmt"
	"syscall"
	"testing"
)

func TestIsTooManyOpenFilesWindows(t *testing.T) {
	if !isTooManyOpenFiles(wsaEMFILE) {
		t.Fatal("expected WSAEMFILE to be classified as too many open files")
	}
	if !isTooManyOpenFiles(fmt.Errorf("accept: %w", wsaEMFILE)) {
		t.Fatal("expected wrapped WSAEMFILE to be classified as too many open files")
	}
	if isTooManyOpenFiles(syscall.EACCES) {
		t.Fatal("expected EACCES not to be classified as too many open files")
	}
}
