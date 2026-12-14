package main

import (
	"log"
	"os"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/server/standard"
	"github.com/sdougbrown/poo/wire"
)

func main() {
	settings, err := config.Load(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	build := core.BuildInfo{Name: "fixture", Version: "1.0.0"}
	srv, err := server.New(standard.Options(settings, config.Overrides{}, os.Args[2], build))
	if err != nil {
		log.Fatal(err)
	}
	if err := wire.Serve(wire.Options{In: os.Stdin, Out: os.Stdout, Factory: srv}); err != nil {
		log.Fatal(err)
	}
}
