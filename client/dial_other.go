//go:build !unix && !windows

package client

import (
	"context"
	"io"
)

// Dial is unsupported on non-unix platforms.
func Dial(context.Context, string) (io.WriteCloser, io.ReadCloser, func() error, error) {
	return nil, nil, nil, ErrServerUnsupported
}
