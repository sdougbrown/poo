package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/wire"
)

// observeSocket is the serve process's observer socket, opened the first
// time the settings or a feed need it and closed when serve ends.
//
// Observation is a read-only side channel, so a socket that cannot be
// created disables observation rather than failing session creation. The
// failure is kept so every caller sees the same error without retrying the
// bind.
type observeSocket struct {
	fleet    *wire.Fleet
	mu       sync.Mutex
	path     string
	close    func()
	err      error
	warnOnce sync.Once
}

// Open listens on the socket if it is not listening yet and reports its path.
func (o *observeSocket) Open() (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.close != nil {
		return o.path, nil
	}
	if o.err != nil {
		return "", o.err
	}
	path, closeObserve, err := listenObserve(o.fleet)
	if err != nil {
		o.err = err
		return "", err
	}
	o.path, o.close = path, closeObserve
	return o.path, nil
}

// openBestEffort opens the observer socket and returns its path, or logs a
// single warning and returns "" when the bind fails. Both startup and feed
// reference resolution share this policy so a failed bind disables observation
// without blocking session or feed starts.
func (o *observeSocket) openBestEffort(prefix string, stderr io.Writer) string {
	path, err := o.Open()
	if err != nil {
		o.warnOnce.Do(func() {
			fmt.Fprintf(stderr, "%s: warning: observe disabled: %v\n", prefix, err)
		})
		return ""
	}
	return path
}

// feedSocket returns the ObserveSocket callback for feeds referencing
// session:observe_socket: the socket path on success, or ("", nil) with a
// single warning when the bind fails so the feed runs without the socket.
func (o *observeSocket) feedSocket(prefix string, stderr io.Writer) func() (string, error) {
	return func() (string, error) {
		return o.openBestEffort(prefix, stderr), nil
	}
}

// openObserveOrWarn opens the observer socket when observation is enabled.
// Observation is a read-only side channel, so a failed bind is logged and
// disabled instead of keeping the server from answering session requests.
func openObserveOrWarn(srv *server.Server, o *observeSocket, prefix string, stderr io.Writer) {
	if !srv.ObservationEnabled() {
		return
	}
	o.openBestEffort(prefix, stderr)
}

// Close stops the socket if it was opened.
func (o *observeSocket) Close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.close != nil {
		o.close()
		o.close = nil
		o.path = ""
	}
}

func listenObserve(fleet *wire.Fleet) (string, func(), error) {
	return listenLocal("observe", func(ctx context.Context, conn net.Conn) {
		client, disconnect := context.WithCancel(ctx)
		defer disconnect()
		// This connection only sends notifications. EOF or any input ends it.
		var reader sync.WaitGroup
		reader.Go(func() {
			var b [1]byte
			conn.Read(b[:])
			disconnect()
		})
		stop := context.AfterFunc(client, func() { conn.Close() })
		defer stop()
		fleet.Observe(client, conn)
		conn.Close()
		reader.Wait()
	})
}

func listenLocal(name string, serve func(context.Context, net.Conn)) (string, func(), error) {
	root, err := config.UserConfigDir()
	if err != nil {
		return "", nil, err
	}
	parent := filepath.Join(root, name)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(parent, "")
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, "wire.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
					continue
				}
			}
			if err != nil {
				return
			}
			wg.Go(func() {
				defer conn.Close()
				stop := context.AfterFunc(ctx, func() { conn.Close() })
				defer stop()
				serve(ctx, conn)
			})
		}
	})
	return path, func() {
		cancel()
		listener.Close()
		wg.Wait()
		os.Remove(dir)
	}, nil
}
