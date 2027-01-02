// Package remote registers the remote backend for durable sessions.
// It does not open a connection until a session selects that backend.
package remote

import (
	"net/url"
	"os"
	"strings"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remote"
)

// init registers the store backends the binary links, so the settings'
// session.durable.store name dispatches to them.
func init() {
	if err := config.RegisterDirlessStoreBackend("remote", openRemoteStore); err != nil {
		panic(err)
	}
}

// openRemoteStore opens the remote session store the settings select.
//
// The URL and credential environment variable come from the settings.
// A missing or invalid value is a configuration error. The token is read
// from the environment at open. The backend keeps no directory, so dir
// is ignored. A missing or unreachable service fails at open or at the
// first operation, never with a local fallback.
func openRemoteStore(_ string, settings config.DurableSettings, build core.BuildInfo) (session.Store, error) {
	rawURL := settings.RemoteURL
	if rawURL == "" {
		return nil, &config.Error{
			Code:    config.CodeInvalid,
			Field:   "session.durable.remote.url",
			Message: "a remote store needs a service URL",
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return nil, &config.Error{
			Code:    config.CodeInvalid,
			Field:   "session.durable.remote.url",
			Message: "must be an http or https URL with a host",
		}
	}
	env := settings.RemoteCredentialEnv
	if env == "" {
		return nil, &config.Error{
			Code:    config.CodeInvalid,
			Field:   "session.durable.remote.credential_env",
			Message: "a remote store needs the environment variable its credential is read from",
		}
	}
	if strings.ContainsRune(env, '=') || strings.ContainsRune(env, 0) {
		return nil, &config.Error{
			Code:    config.CodeInvalid,
			Field:   "session.durable.remote.credential_env",
			Message: "must name an environment variable, without '=' or NUL",
		}
	}
	token := os.Getenv(env)
	if token == "" {
		return nil, &config.Error{
			Code:    config.CodeInvalid,
			Field:   "session.durable.remote.credential_env",
			Message: "the environment variable " + env + " is unset or empty",
		}
	}
	return remote.New(rawURL, token,
		remote.WithBuild(build),
		remote.WithLeaseOptions(session.LeaseOptions{TTL: settings.LeaseTTL}),
		remote.WithDurableOptions(session.DurableOptions{MaxResumptions: settings.MaxResumptions}),
	)
}
