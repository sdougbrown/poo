package main

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/sdougbrown/poo/exec"
	"github.com/sdougbrown/poo/hook"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/viewhost"
	"github.com/sdougbrown/poo/wire"
)

// linkedView returns the view host `poo serve` links, or nil when the
// factory publishes no live state: the host renders from a session's live
// state, so a server without it has no view to serve.
func linkedView(srv *server.Server) func(wire.ViewConn) wire.ViewHost {
	if !srv.Capabilities().LiveState {
		return nil
	}
	return viewhost.New(viewhost.Options{Git: gitRunner(srv.ProbeEnv())})
}

// gitRunner runs the view host's repository reads where a session's own
// commands run: on the settings' executor, with the environment a tool's
// child gets. A binary that links no executor reads no repository.
func gitRunner(probes hook.ProbeEnv) viewhost.GitRunner {
	if probes.Executor == nil {
		return nil
	}
	return func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		var out bytes.Buffer
		proc, err := probes.Executor.Start(ctx, exec.Command{Argv: argv, Dir: dir, Env: probes.Env, Stderr: io.Discard}, &out)
		if err != nil {
			return nil, err
		}
		code, err := proc.Wait()
		if err != nil {
			return nil, err
		}
		if code != 0 {
			return nil, fmt.Errorf("%s exited with %d", argv[0], code)
		}
		return out.Bytes(), nil
	}
}
