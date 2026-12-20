//go:build unix

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall"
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
