package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
)

const EnvServer = "POO_SERVER"

// MaxUnixSocketPathLen leaves room for the terminating NUL on macOS.
const MaxUnixSocketPathLen = 103

// ValidateSocketPath accepts an absolute path with an optional unix:// prefix.
func ValidateSocketPath(raw string) (string, error) {
	path := strings.TrimPrefix(raw, "unix://")
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) || strings.Contains(path+"/", "/../") {
		return "", errors.New("server socket must be an absolute path without NUL or .. components")
	}
	clean := filepath.Clean(path)
	if clean == "/" {
		return "", errors.New("server socket must name a file path, not /")
	}
	if len(path) > MaxUnixSocketPathLen {
		return "", fmt.Errorf("server socket path exceeds %d bytes", MaxUnixSocketPathLen)
	}
	return clean, nil
}

// DefaultServerSocket resolves the environment override, setting or OS default.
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
	home, _ := lookupEnv("HOME")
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
	ErrServerNotRunning = errors.New("server not running")
	ErrServerPermission = errors.New("server socket permission denied")
)

type closeFunc func() error

func (f closeFunc) Close() error { return f() }

// Dial returns the same streams as StartServer. Close the writer to signal
// EOF, drain the reader, then call wait to release the connection.
func Dial(ctx context.Context, addr string) (io.WriteCloser, io.ReadCloser, func() error, error) {
	path, err := ValidateSocketPath(addr)
	if err != nil {
		return nil, nil, nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		switch {
		case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
			err = fmt.Errorf("%w: %w", ErrServerNotRunning, err)
		case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
			err = fmt.Errorf("%w: %w", ErrServerPermission, err)
		}
		return nil, nil, nil, err
	}
	socket := conn.(*net.UnixConn)
	writer := struct {
		io.Writer
		io.Closer
	}{socket, closeFunc(sync.OnceValue(socket.CloseWrite))}
	reader := struct {
		io.Reader
		io.Closer
	}{socket, closeFunc(sync.OnceValue(socket.CloseRead))}
	return writer, reader, sync.OnceValue(socket.Close), nil
}
