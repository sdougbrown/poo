package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/internal/configdir"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

type serverOptions struct {
	sharedFlags
	workingDir string
	listen     string
}

func (o *serverOptions) bind(inv clicontract.Invocation) {
	o.sharedFlags.bind(inv)
	o.workingDir = inv.Flags["working-dir"]
	o.listen = inv.Flags["listen"]
}

type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

func serverExitCode(err error) int {
	var u usageError
	if errors.As(err, &u) {
		return usageExitCode
	}
	return operationalExitCode
}

func handleServer(ctx context.Context, inv clicontract.Invocation, stderr io.Writer) exit {
	var o serverOptions
	o.bind(inv)
	if err := o.checkUnmatched(); err != nil {
		fmt.Fprintf(stderr, "poo server: %v\n", err)
		return exit{usageExitCode}
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restore default signal handling once shutdown begins so a second
	// SIGINT/SIGTERM terminates immediately instead of leaving teardown stuck.
	restore := context.AfterFunc(ctx, stop)
	defer restore()
	if err := runServer(ctx, o, stderr); err != nil {
		fmt.Fprintf(stderr, "poo server: %v\n", err)
		return exit{serverExitCode(err)}
	}
	return exit{}
}

// serverRootIndexPath stores the cross-repo session-root index in the user
// state directory ($XDG_STATE_HOME/poo or ~/.local/state/poo). Unlike the
// Unix socket (client.DefaultServerSocket, which intentionally ignores
// XDG_STATE_HOME so socket paths stay short and local), this file has no
// sun_path length limit and follows XDG state conventions.
func serverRootIndexPath() (string, error) {
	dir, err := configdir.State()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "session-roots.json"), nil
}

func resolveServerSocket(explicit string, loadSettings func() (*config.Settings, error)) (string, error) {
	if explicit != "" {
		path, err := client.ValidateSocketPath(explicit)
		if err != nil {
			return "", usageError{err}
		}
		return path, nil
	}
	settings, err := loadSettings()
	if err != nil {
		return "", usageError{err}
	}
	path, err := client.DefaultServerSocket(os.LookupEnv, settings.Server.Socket)
	if err != nil {
		return "", usageError{err}
	}
	return path, nil
}

func runServer(ctx context.Context, o serverOptions, stderr io.Writer) error {
	settings, err := o.userSettings()
	if err != nil {
		return usageError{err}
	}
	path, err := resolveServerSocket(o.listen, func() (*config.Settings, error) { return settings, nil })
	if err != nil {
		return err
	}
	dir, err := workingDirectory(o.workingDir)
	if err != nil {
		return usageError{err}
	}
	overrides, err := o.overrides()
	if err != nil {
		return usageError{err}
	}
	rootIndexPath, err := serverRootIndexPath()
	if err != nil {
		return err
	}
	socket, err := listenServer(path)
	if err != nil {
		return err
	}
	path = socket.Addr().String()
	fleet := wire.NewFleet()
	observe := &observeSocket{fleet: fleet}
	options := pooOptions(settings, overrides, dir)
	options.DiscoverPerWorkingDir = true
	options.ExplicitSettingsPath = o.settingsFile
	options.RootIndexPath = rootIndexPath
	options.ObserveSocket = observe.Open
	srv, err := server.New(options)
	if err == nil && srv.ObservationEnabled() {
		_, err = observe.Open()
	}
	if err != nil {
		observe.Close()
		return errors.Join(err, socket.release())
	}
	if warning := srv.Warning(); warning != "" {
		fmt.Fprintf(stderr, "poo server: warning: %s\n", warning)
	}
	hub := wire.NewHub()
	version := buildVersion().String()
	opts := wire.Options{Hub: hub, Observe: fleet, Factory: srv, View: linkedView(srv), Extension: linkedExtension(), Build: protocol.Build{Name: "poo", Version: version, PooVersion: version}}
	fmt.Fprintf(stderr, "listening on %s\n", path)
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	var handlers sync.WaitGroup
	var clients sync.Map
	for {
		conn, acceptErr := socket.Accept()
		if acceptErr != nil {
			if ctx.Err() == nil || !errors.Is(acceptErr, net.ErrClosed) {
				err = acceptErr
			}
			break
		}
		clients.Store(conn, true)
		handlers.Go(func() {
			defer clients.Delete(conn)
			defer conn.Close()
			session := opts
			session.In = conn
			session.Out = conn
			// A transport failure ends only this connection, not its sessions.
			_ = wire.Serve(session)
		})
	}
	socket.Close()
	hub.Close()
	clients.Range(func(key, _ any) bool { key.(net.Conn).Close(); return true })
	waitErr := hub.Wait(context.Background())
	handlers.Wait()
	observe.Close()
	return errors.Join(err, waitErr, socket.release())
}

const serverDialTimeout = 5 * time.Second

func dialServerSocket(ctx context.Context, path string) (io.WriteCloser, io.ReadCloser, func() error, error) {
	dialCtx, cancelDial := context.WithTimeout(ctx, serverDialTimeout)
	defer cancelDial()
	return client.Dial(dialCtx, path)
}

func dialServerControl(ctx context.Context, inv clicontract.Invocation) (*client.Conn, func(), error) {
	var flags sharedFlags
	flags.bind(inv)
	path, err := resolveServerSocket(inv.Flags["server"], flags.userSettings)
	if err != nil {
		return nil, nil, err
	}
	in, out, closeSocket, err := dialServerSocket(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = closeSocket() })
	c := client.Start(out, in)
	cleanup := func() {
		stop()
		_ = in.Close()
		_ = closeSocket()
		<-c.Done()
	}
	params := protocol.InitializeParams{ProtocolVersions: []int{protocol.Version}, Client: protocol.Client{Name: "poo", Version: buildVersion().String()}}
	if err = c.Call(protocol.MethodInitialize, params, nil); err != nil {
		cleanup()
		return nil, nil, err
	}
	return c, cleanup, nil
}

func serverKill(ctx context.Context, inv clicontract.Invocation, stdout io.Writer) error {
	c, cleanup, err := dialServerControl(ctx, inv)
	if err != nil {
		return err
	}
	defer cleanup()
	id := inv.Args[0]
	if err = c.Call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: id, IfIdle: false}, nil); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "Closed session %s.\n", id)
	return err
}

func serverPS(ctx context.Context, inv clicontract.Invocation, stdout io.Writer) error {
	c, cleanup, err := dialServerControl(ctx, inv)
	if err != nil {
		return err
	}
	defer cleanup()
	rows := []protocol.SessionRow{}
	query := protocol.ListParams{LiveOnly: true, Limit: protocol.DefaultSessionListLimit}
	for {
		var page protocol.ListResult
		if err = c.Call(protocol.MethodSessionList, query, &page); err != nil {
			return err
		}
		rows = append(rows, page.Sessions...)
		if !page.HasMore {
			break
		}
		if len(page.Sessions) == 0 {
			return errors.New("session/list returned an empty non-final page")
		}
		query.Before = rows[len(rows)-1].SessionID
	}
	if inv.Bools["json"] {
		return json.NewEncoder(stdout).Encode(rows)
	}
	if len(rows) == 0 {
		_, err = fmt.Fprintln(stdout, "No live sessions.")
		return err
	}
	table := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "ID\tNAME\tWORKDIR\tATTACHED\tRUN\tJOBS\tFEEDS")
	for _, row := range rows {
		fmt.Fprintf(table, "%s\t%s\t%s\t%d\t%t\t%d\t%d\n",
			sanitize.Line(row.SessionID),
			sanitize.Line(row.Name),
			sanitize.Line(row.WorkingDir),
			row.Attachments,
			row.Running,
			row.ActiveJobs,
			row.ActiveFeeds)
	}
	return table.Flush()
}
