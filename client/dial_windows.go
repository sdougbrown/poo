//go:build windows

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
)

type closeFunc func() error

func (f closeFunc) Close() error { return f() }

// The Windows errors a failed dial reports: the winsock pair and the
// Win32 pair Go's net package may wrap.
const (
	wsaECONNREFUSED   = syscall.Errno(10061)
	wsaEACCES         = syscall.Errno(10013)
	errorFileNotFound = syscall.Errno(2)
	errorAccessDenied = syscall.Errno(5)
)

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
		case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOENT),
			errors.Is(err, errorFileNotFound), errors.Is(err, syscall.ECONNREFUSED),
			errors.Is(err, wsaECONNREFUSED):
			err = fmt.Errorf("%w: %w", ErrServerNotRunning, err)
		case errors.Is(err, errorAccessDenied), errors.Is(err, wsaEACCES),
			errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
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
