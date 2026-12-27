package main

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/internal/commands"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/hook"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/ui/viewhost"
	"github.com/sdougbrown/poo/ui/viewhost/plugin"
	"github.com/sdougbrown/poo/wire"
)

// linkedView returns the view host `poo serve` links, or nil when the
// factory publishes no live state: the host renders from a session's live
// state, so a server without it has no view to serve. The person's UI plugins
// load from the same directory at startup and on explicit reload.
func linkedView(srv *server.Server) func(wire.ViewConn) wire.ViewHost {
	if !srv.Capabilities().LiveState {
		return nil
	}
	probes := srv.ProbeEnv()
	registry := registryRunner(srv.Registry(), probes)
	if srv.DiscoversPerWorkingDir() {
		registry = sessionRegistry(func(id string) (*cli.Catalog, hook.ProbeEnv) {
			return srv.RegistryFor(id), srv.ProbeEnvFor(id)
		})
	}
	dir := pluginDir()
	load := func() *plugin.Set {
		return plugin.Load(dir, plugin.WithReserved(commands.Reserved()...), plugin.WithReserved(viewhost.ReloadSlash))
	}
	return viewhost.New(viewhost.Options{
		Git:             gitRunner(probes),
		Plugins:         load(),
		ReloadPlugins:   load,
		DisplaySettings: config.DisplaySettings,
		Registry:        registry,
	})
}

// pluginDir is where the person's UI plugins live: the ui directory the
// config package resolves beside poo's user config directory.
func pluginDir() string {
	dir, err := config.UIDir()
	if err != nil {
		return ""
	}
	return dir
}

// maxGitOutputBytes is the most output a repository read may fill: a status
// listing that large is past what a footer names, and the read repeats on
// its interval, so a worktree's size does not dictate memory the serve
// process holds. A read that goes past the cap fails, and the host shows no
// repository until a poll fits.
const maxGitOutputBytes = 256 << 10

// gitCapture collects a repository read's output up to the cap. It never
// fails a write: the executor keeps writing whatever the sink takes, and a
// sink that returned an error would leave the process blocked with its
// output half-read. The bytes past the cap are dropped.
type gitCapture struct {
	buf  bytes.Buffer
	over bool
}

func (b *gitCapture) Write(p []byte) (int, error) {
	n := len(p)
	left := maxGitOutputBytes - b.buf.Len()
	if left >= n {
		b.buf.Write(p)
		return n, nil
	}
	if left > 0 {
		b.buf.Write(p[:left])
	}
	b.over = true
	return n, nil
}

// gitRunner runs the view host's repository reads where a session's own
// commands run: on the settings' executor, with the environment a tool's
// child gets. A binary that links no executor reads no repository.
func gitRunner(probes hook.ProbeEnv) viewhost.GitRunner {
	if probes.Executor == nil {
		return nil
	}
	return func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		out := &gitCapture{}
		proc, err := probes.Executor.Start(ctx, exec.Command{Argv: argv, Dir: dir, Env: probes.Env, Stderr: io.Discard}, out)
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
		if out.over {
			return nil, fmt.Errorf("git: the output went past its %d-byte cap", maxGitOutputBytes)
		}
		return out.buf.Bytes(), nil
	}
}
