package remoteserve

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"strings"
	"time"
)

// DefaultMaxBodyBytes is the default limit on one request body, in
// bytes. The limit applies to the encoded JSON body, so base64 record
// expansion counts against it.
const DefaultMaxBodyBytes int64 = 8 << 20

// ShutdownTimeout is how long a cancelled Serve drains in-flight
// requests before it force-closes their connections.
const ShutdownTimeout = 5 * time.Second

const readHeaderTimeout = 10 * time.Second

// Server is an authenticated remote session store service over one
// Backend.
type Server struct {
	backend         Backend
	token           string
	tokenHash       [sha256.Size]byte
	maxBodyBytes    int64
	logger          *slog.Logger
	shutdownTimeout time.Duration
	handler         http.Handler
}

// Option configures a Server.
type Option func(*Server)

// WithMaxBodyBytes sets the limit on one request body, in bytes. The
// default is DefaultMaxBodyBytes; a non-positive limit is ignored.
func WithMaxBodyBytes(limit int64) Option {
	return func(s *Server) {
		if limit > 0 {
			s.maxBodyBytes = limit
		}
	}
}

// WithLogger sets the logger internal failures are logged through. The
// default discards log output, and no request header or token is ever
// logged.
func WithLogger(logger *slog.Logger) Option {
	return func(s *Server) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// New returns a service over backend that authenticates requests with
// token.
//
// A nil backend, a typed-nil backend or an empty token is refused, so a
// misconfigured service cannot start.
func New(backend Backend, token string, opts ...Option) (*Server, error) {
	if nilBackend(backend) {
		return nil, errors.New("remoteserve: a backend is required")
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("remoteserve: a bearer token is required")
	}
	s := &Server{
		backend:         backend,
		token:           token,
		maxBodyBytes:    DefaultMaxBodyBytes,
		logger:          slog.New(slog.DiscardHandler),
		shutdownTimeout: ShutdownTimeout,
	}
	s.tokenHash = sha256.Sum256([]byte(token))
	for _, opt := range opts {
		opt(s)
	}
	s.handler = s.withAuth(s.guardPath(s.routes()))
	return s, nil
}

// nilBackend reports whether backend is nil or a typed nil value.
func nilBackend(backend Backend) bool {
	if backend == nil {
		return true
	}
	v := reflect.ValueOf(backend)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	}
	return false
}

// Handler returns the service's HTTP handler.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// ServeConfig holds a listener's validated serving configuration.
// PrepareServe builds it once, and ServePrepared serves the same listener
// with it.
type ServeConfig struct {
	prepared  bool
	ln        net.Listener
	tlsConfig *tls.Config
}

// PrepareServe validates the listener and loads its TLS material once.
//
// Without a certificate and key the listener serves plaintext HTTP on any
// address. With both certFile and keyFile set it loads the certificate pair
// for HTTPS. A partial pair or unreadable TLS material is refused. The
// prepared configuration is bound to ln: ServePrepared refuses any other
// listener. PrepareServe leaves ln open on error; Serve closes it on every
// startup failure.
func PrepareServe(ln net.Listener, certFile, keyFile string) (*ServeConfig, error) {
	if ln == nil {
		return nil, errors.New("remoteserve: a listener is required")
	}
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("remoteserve: a TLS certificate and key must be set together")
	}
	useTLS := certFile != "" && keyFile != ""
	if !useTLS {
		return &ServeConfig{prepared: true, ln: ln}, nil
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("remoteserve: loading the TLS certificate: %w", err)
	}
	return &ServeConfig{
		prepared: true,
		ln:       ln,
		tlsConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		},
	}, nil
}

// sameListener reports whether a and b identify the same listener value.
func sameListener(a, b net.Listener) bool {
	if a == nil || b == nil {
		return a == b
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() || !va.Comparable() {
		return false
	}
	return a == b
}

// Serve serves the handler on ln until ctx is cancelled or serving
// fails.
//
// Without a certificate and key, Serve serves plaintext HTTP on any
// listener. With both tlsCert and tlsKey set, it serves HTTPS only,
// using the loaded certificate and TLS 1.2 or later. A partial
// certificate pair or unreadable TLS material fails before any
// connection is served, and the listener is closed on every startup
// failure. When ctx is cancelled or serving fails, active requests
// drain within ShutdownTimeout before their connections are
// force-closed; Serve joins the serving goroutine before it returns. A
// serving failure is returned after the cleanup, preserving the
// original error even when teardown also fails.
func (s *Server) Serve(ctx context.Context, ln net.Listener, tlsCert, tlsKey string) error {
	cfg, err := PrepareServe(ln, tlsCert, tlsKey)
	if err != nil {
		if ln != nil {
			_ = ln.Close()
		}
		return err
	}
	return s.servePrepared(ctx, cfg)
}

// ServePrepared serves the handler on ln with a configuration built by
// PrepareServe until ctx is cancelled or serving fails.
//
// ln must be the listener PrepareServe validated; any other listener is
// refused and closed before serving. TLS material is used as prepared;
// certificate files are not reopened. When ctx is cancelled or serving
// fails, active requests drain within ShutdownTimeout before their
// connections are force-closed; ServePrepared joins the serving goroutine
// before it returns. A serving failure is returned after the cleanup,
// preserving the original error even when teardown also fails.
func (s *Server) ServePrepared(ctx context.Context, ln net.Listener, cfg *ServeConfig) error {
	if ln == nil {
		return errors.New("remoteserve: a listener is required")
	}
	if cfg == nil || !cfg.prepared || cfg.ln == nil {
		_ = ln.Close()
		return errors.New("remoteserve: a prepared serving configuration is required")
	}
	if !sameListener(ln, cfg.ln) {
		_ = ln.Close()
		return errors.New("remoteserve: the prepared serving configuration belongs to a different listener")
	}
	return s.servePrepared(ctx, cfg)
}

// servePrepared serves the listener held by a prepared configuration and
// rechecks its transport policy.
func (s *Server) servePrepared(ctx context.Context, cfg *ServeConfig) error {
	ln := cfg.ln
	tlsConfig := cfg.tlsConfig
	useTLS := tlsConfig != nil

	errorLog := log.New(io.Discard, "", 0)
	if s.logger != nil {
		errorLog = log.New(httpErrorWriter{logger: s.logger}, "", 0)
	}
	srv := &http.Server{
		Handler:                      s.handler,
		ReadHeaderTimeout:            readHeaderTimeout,
		ErrorLog:                     errorLog,
		TLSConfig:                    tlsConfig,
		DisableGeneralOptionsHandler: true,
	}

	errCh := make(chan error, 1)
	go func() {
		if useTLS {
			errCh <- srv.ServeTLS(ln, "", "")
			return
		}
		errCh <- srv.Serve(ln)
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		_ = s.teardown(srv)
		return err
	case <-ctx.Done():
		shutdownErr := s.teardown(srv)
		serveErr := <-errCh
		servingFailed := serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed)
		if servingFailed && shutdownErr != nil {
			return errors.Join(serveErr, shutdownErr)
		}
		if servingFailed {
			return serveErr
		}
		if shutdownErr != nil {
			return shutdownErr
		}
		return nil
	}
}

// httpErrorWriter translates net/http's own diagnostics into fixed safe
// classifications. net/http logs recovered handler panic values,
// request details and handshake reasons verbatim, so none of that text
// enters the service logger.
type httpErrorWriter struct {
	logger *slog.Logger
}

func (w httpErrorWriter) Write(p []byte) (int, error) {
	if w.logger != nil {
		if strings.HasPrefix(string(p), "http: panic serving ") {
			w.logger.Error("remoteserve: handler panicked")
		} else {
			w.logger.Error("remoteserve: http server error")
		}
	}
	return len(p), nil
}

// teardown drains active requests within the shutdown timeout and
// force-closes their connections when the drain does not finish.
func (s *Server) teardown(srv *http.Server) error {
	drainCtx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()
	shutdownErr := srv.Shutdown(drainCtx)
	if shutdownErr != nil {
		_ = srv.Close()
	}
	return shutdownErr
}
