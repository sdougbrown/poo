package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/session/remoteserve"
	"github.com/sdougbrown/poo/session/sqlite"
)

// sessionsServeDefaultListen is the address `poo sessions serve` listens
// on when --listen names none: loopback only, so development needs no
// TLS.
const sessionsServeDefaultListen = "127.0.0.1:8080"

// sessionsServeOptions are the flags of `poo sessions serve`.
type sessionsServeOptions struct {
	sharedFlags
	// listen is the TCP address the service listens on.
	listen string
	// tokenEnv names the environment variable holding the bearer token.
	// It overrides session.durable.remote.token_env.
	tokenEnv string
	// tlsCert and tlsKey are the TLS certificate and key files. Both must
	// be set or neither.
	tlsCert string
	tlsKey  string
}

// bind reads the serve flags out of a parsed invocation.
func (o *sessionsServeOptions) bind(inv clicontract.Invocation) {
	o.sharedFlags.bind(inv)
	o.listen = inv.Flags["listen"]
	o.tokenEnv = inv.Flags["token-env"]
	o.tlsCert = inv.Flags["tls-cert"]
	o.tlsKey = inv.Flags["tls-key"]
}

// sessionsServeCommand declares `poo sessions serve`.
func sessionsServeCommand(stdout io.Writer) *clicontract.Command {
	return &clicontract.Command{
		Name:  "serve",
		Short: "Host the remote session store over HTTP(S)",
		Flags: []clicontract.Flag{
			{Name: "listen", Kind: clicontract.String, Default: sessionsServeDefaultListen, Usage: "TCP address to listen on"},
			{Name: "token-env", Kind: clicontract.String, Usage: "Environment variable holding the bearer token (overrides session.durable.remote.token_env)"},
			{Name: "tls-cert", Kind: clicontract.String, Usage: "TLS certificate file; requires --tls-key"},
			{Name: "tls-key", Kind: clicontract.String, Usage: "TLS key file; requires --tls-cert"},
		},
		Handle: func(ctx context.Context, inv clicontract.Invocation, cmdStderr io.Writer) (any, error) {
			return handleSessionsServe(ctx, inv, stdout, cmdStderr), nil
		},
	}
}

// handleSessionsServe executes `poo sessions serve`.
//
// The service is backed by the SQLite store in the session directory.
// The token is read from the environment variable the flags or settings
// name. The service refuses to start when that variable is unset or
// empty. Plaintext HTTP is allowed on a loopback listener only. Any
// other listener requires both --tls-cert and --tls-key.
func handleSessionsServe(parent context.Context, inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	var o sessionsServeOptions
	o.bind(inv)

	settings, err := o.settings("")
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{usageExitCode}
	}
	reportSettingsWarnings(stderr, "poo sessions serve", settings)

	envName := o.tokenEnv
	if envName == "" {
		envName = settings.DurableSettings().RemoteTokenEnv
	}
	if envName == "" {
		fmt.Fprintln(stderr, "poo sessions serve: no token environment variable: give --token-env or set session.durable.remote.token_env")
		return exit{usageExitCode}
	}
	token := os.Getenv(envName)
	if token == "" {
		fmt.Fprintf(stderr, "poo sessions serve: the token environment variable %s is unset or empty\n", envName)
		return exit{usageExitCode}
	}
	if (o.tlsCert == "") != (o.tlsKey == "") {
		fmt.Fprintln(stderr, "poo sessions serve: --tls-cert and --tls-key must be set together")
		return exit{usageExitCode}
	}
	if o.tlsCert != "" {
		if _, err := tls.LoadX509KeyPair(o.tlsCert, o.tlsKey); err != nil {
			fmt.Fprintf(stderr, "poo sessions serve: loading the TLS certificate: %v\n", err)
			return exit{operationalExitCode}
		}
	}

	overrides, err := o.overrides()
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{usageExitCode}
	}
	dir, err := config.SessionDirectory(settings, overrides)
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{usageExitCode}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{operationalExitCode}
	}
	service, err := sqlite.NewService(filepath.Join(dir, "sessions.db"))
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{operationalExitCode}
	}
	defer func() { _ = service.Close() }()
	srv, err := remoteserve.New(service, token)
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{operationalExitCode}
	}
	ln, err := net.Listen("tcp", o.listen)
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{operationalExitCode}
	}
	defer func() { _ = ln.Close() }()
	if o.tlsCert == "" && !isLoopbackListener(ln) {
		fmt.Fprintf(stderr, "poo sessions serve: plaintext HTTP is allowed on loopback only; configure --tls-cert and --tls-key for %s\n", ln.Addr())
		return exit{operationalExitCode}
	}
	fmt.Fprintf(stderr, "listening on %s\n", ln.Addr())

	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	restore := context.AfterFunc(ctx, stop)
	defer restore()
	if err := srv.Serve(ctx, ln, o.tlsCert, o.tlsKey); err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{operationalExitCode}
	}
	return exit{}
}

// isLoopbackListener reports whether the listener is bound to a loopback
// address.
func isLoopbackListener(ln net.Listener) bool {
	if ln == nil || ln.Addr() == nil {
		return false
	}
	host, _, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
