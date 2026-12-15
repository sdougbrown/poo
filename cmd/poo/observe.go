package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/wire"
)

// observeSocket is the serve process's observer socket, opened the first
// time the settings or a feed need it and closed when serve ends.
type observeSocket struct {
	fleet *wire.Fleet
	mu    sync.Mutex
	path  string
	close func()
}

// Open listens on the socket if it is not listening yet and reports its path.
func (o *observeSocket) Open() (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.close == nil {
		path, closeObserve, err := listenObserve(o.fleet)
		if err != nil {
			return "", err
		}
		o.path, o.close = path, closeObserve
	}
	return o.path, nil
}

// Close stops the socket if it was opened.
func (o *observeSocket) Close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.close != nil {
		o.close()
		o.close = nil
	}
}

// Each serve process owns a private directory, including while it binds.
func listenObserve(fleet *wire.Fleet) (string, func(), error) {
	root, err := config.UserConfigDir()
	if err != nil {
		return "", nil, err
	}
	parent := filepath.Join(root, "observe")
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
		os.Remove(dir)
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
				client, disconnect := context.WithCancel(ctx)
				defer disconnect()
				stop := context.AfterFunc(client, func() { conn.Close() })
				defer stop()
				// This connection only sends notifications. EOF or any input ends it.
				wg.Go(func() {
					var b [1]byte
					conn.Read(b[:])
					disconnect()
				})
				fleet.Observe(client, conn)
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
