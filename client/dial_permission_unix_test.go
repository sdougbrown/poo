//go:build unix

package client

import (
	"errors"
	"os"
	"testing"
)

func TestDialPermission(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses socket permissions")
	}
	path := socketPath(t)
	listenSocket(t, path)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	_, _, wait, err := Dial(t.Context(), path)
	if err == nil {
		wait()
	}
	if !errors.Is(err, ErrServerPermission) {
		t.Fatalf("got %v, want permission denial", err)
	}
}
