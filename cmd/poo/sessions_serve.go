package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/session/remoteserve"
	"github.com/sdougbrown/poo/session/sqlite"
)

// sessionsServeDefaultListen is the address `poo sessions serve` listens
// on when --listen names none: loopback only.
const sessionsServeDefaultListen = "127.0.0.1:8080"

// sessionsServeOptions are the flags of `poo sessions serve`.
type sessionsServeOptions struct {
	sharedFlags
	// listen is the TCP address the service listens on.
	listen string
	// credentialEnv names the environment variable holding the bearer token.
	// It overrides session.durable.remote.credential_env.
	credentialEnv string
	// tlsCert and tlsKey are the TLS certificate and key files. Both must
	// be set or neither.
	tlsCert string
	tlsKey  string
}

// bind reads the serve flags out of a parsed invocation.
func (o *sessionsServeOptions) bind(inv clicontract.Invocation) {
	o.sharedFlags.bind(inv)
	o.listen = inv.Flags["listen"]
	o.credentialEnv = inv.Flags["credential-env"]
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
			{Name: "credential-env", Kind: clicontract.String, Usage: "Environment variable holding the bearer token (overrides session.durable.remote.credential_env)"},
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
// empty. The service serves HTTP on any listen address unless both
// --tls-cert and --tls-key enable HTTPS, and it warns on stderr when it
// listens outside loopback without TLS.
func handleSessionsServe(parent context.Context, inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	var o sessionsServeOptions
	o.bind(inv)

	settings, err := o.settings("")
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{usageExitCode}
	}
	reportSettingsWarnings(stderr, "poo sessions serve", settings)

	envName := o.credentialEnv
	if envName == "" {
		envName = settings.DurableSettings().RemoteCredentialEnv
	}
	if envName == "" {
		fmt.Fprintln(stderr, "poo sessions serve: no credential environment variable: give --credential-env or set session.durable.remote.credential_env")
		return exit{usageExitCode}
	}
	token := os.Getenv(envName)
	if token == "" {
		fmt.Fprintf(stderr, "poo sessions serve: the credential environment variable %s is unset or empty\n", envName)
		return exit{usageExitCode}
	}
	if (o.tlsCert == "") != (o.tlsKey == "") {
		fmt.Fprintln(stderr, "poo sessions serve: --tls-cert and --tls-key must be set together")
		return exit{usageExitCode}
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
	ln, err := net.Listen("tcp", o.listen)
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{operationalExitCode}
	}
	defer func() { _ = ln.Close() }()
	serveConfig, err := remoteserve.PrepareServe(ln, o.tlsCert, o.tlsKey)
	if err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{operationalExitCode}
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

	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	restore := context.AfterFunc(ctx, stop)
	defer restore()
	if warning := plaintextExposureWarning(ln.Addr(), o.tlsCert != "" && o.tlsKey != ""); warning != "" {
		fmt.Fprintln(stderr, warning)
	}
	fmt.Fprintf(stderr, "listening on %s\n", ln.Addr())
	if err := srv.ServePrepared(ctx, ln, serveConfig); err != nil {
		fmt.Fprintf(stderr, "poo sessions serve: %v\n", err)
		return exit{operationalExitCode}
	}
	return exit{}
}

// plaintextExposureWarning returns the startup warning for a plaintext
// listener bound outside loopback, or the empty string when TLS is
// configured or the bound address is loopback. Exposure is judged from
// the bound address, so a wildcard address warns.
func plaintextExposureWarning(addr net.Addr, useTLS bool) string {
	if useTLS {
		return ""
	}
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp.IP.IsLoopback() {
		return ""
	}
	return "poo sessions serve: warning: plaintext HTTP exposes the bearer token and session data on the network"
}
