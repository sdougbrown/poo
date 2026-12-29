//go:build !unix && !windows

package main

import (
	"net"
	"os"

	"github.com/sdougbrown/poo/client"
)

type serverSocket struct{}

func serverOwned(string, os.FileInfo) bool      { return false }
func serverDirPrivate(string, os.FileInfo) bool { return false }

func listenServer(string) (*serverSocket, error) {
	return nil, client.ErrServerUnsupported
}

func (*serverSocket) Accept() (net.Conn, error) { return nil, client.ErrServerUnsupported }
func (*serverSocket) Addr() net.Addr            { return nil }
func (*serverSocket) Close() error              { return nil }
func (*serverSocket) release() error            { return nil }
