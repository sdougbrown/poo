//go:build !unix

package main

import (
	"net"

	"github.com/sdougbrown/poo/client"
)

type serverSocket struct{}

func listenServer(string) (*serverSocket, error) {
	return nil, client.ErrServerUnsupported
}

func (*serverSocket) Accept() (net.Conn, error) { return nil, client.ErrServerUnsupported }
func (*serverSocket) Addr() net.Addr            { return nil }
func (*serverSocket) Close() error              { return nil }
func (*serverSocket) release() error            { return nil }
