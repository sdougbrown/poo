package client

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const EnvServer = "POO_SERVER"

// MaxUnixSocketPathLen leaves room for the terminating NUL on macOS.
const MaxUnixSocketPathLen = 103

// ValidateSocketPath accepts an absolute path with an optional unix:// prefix.
func ValidateSocketPath(raw string) (string, error) {
	path := strings.TrimPrefix(raw, "unix://")
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) || hasTraversalSegment(path) {
		return "", errors.New("server socket must be an absolute path without NUL or .. components")
	}
	clean := filepath.Clean(path)
	if clean == filepath.VolumeName(clean)+string(filepath.Separator) {
		return "", errors.New("server socket must name a file path, not /")
	}
	if len(path) > MaxUnixSocketPathLen {
		return "", fmt.Errorf("server socket path exceeds %d bytes", MaxUnixSocketPathLen)
	}
	return clean, nil
}

// hasTraversalSegment reports whether any segment is a parent-directory
// traversal, including the forms Win32 normalizes to ".." by trimming
// trailing dots and spaces.
func hasTraversalSegment(path string) bool {
	for len(path) > 0 {
		var segment string
		if i := strings.IndexAny(path, `/\`); i >= 0 {
			segment, path = path[:i], path[i+1:]
		} else {
			segment, path = path, ""
		}
		if isTraversalSegment(segment) {
			return true
		}
	}
	return false
}

func isTraversalSegment(segment string) bool {
	if segment == "" || segment == "." {
		return false
	}
	if strings.TrimRight(segment, ". ") == ".." {
		return true
	}
	return strings.ContainsRune(segment, '.') && strings.Trim(segment, ". ") == ""
}

// DefaultServerSocket resolves the environment override, setting or OS default.
// On Linux, an absolute XDG_RUNTIME_DIR takes precedence; otherwise the socket
// defaults to ~/.local/state/poo/server.sock (intentionally independent of
// XDG_STATE_HOME so Unix socket paths stay short and local).
func DefaultServerSocket(lookupEnv func(string) (string, bool), configured string) (string, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	if addr, _ := lookupEnv(EnvServer); addr != "" {
		return ValidateSocketPath(addr)
	}
	if configured != "" {
		return ValidateSocketPath(configured)
	}
	if runtime.GOOS == "linux" {
		if dir, _ := lookupEnv("XDG_RUNTIME_DIR"); filepath.IsAbs(dir) {
			return ValidateSocketPath(filepath.Join(dir, "poo", "server.sock"))
		}
	}
	homeEnv := "HOME"
	if runtime.GOOS == "windows" {
		homeEnv = "USERPROFILE"
	}
	home, _ := lookupEnv(homeEnv)
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", err
		}
	}
	return ValidateSocketPath(filepath.Join(home, ".local", "state", "poo", "server.sock"))
}

var (
	ErrServerNotRunning  = errors.New("server not running")
	ErrServerPermission  = errors.New("server socket permission denied")
	ErrServerUnsupported = errors.New("unix socket server is only supported on unix platforms")
)
