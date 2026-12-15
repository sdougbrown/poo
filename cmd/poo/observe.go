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

// Each serve process owns a private directory, including while it binds.
func listenObserve(fleet *wire.Fleet) (func(), error) {
	root, err := config.UserConfigDir()
	if err != nil {
		return nil, err
	}
	parent := filepath.Join(root, "observe")
	if err := os.MkdirAll(parent, 0700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, "")
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", filepath.Join(dir, "wire.sock"))
	if err != nil {
		os.Remove(dir)
		return nil, err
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
	return func() {
		cancel()
		listener.Close()
		wg.Wait()
		os.Remove(dir)
	}, nil
}
