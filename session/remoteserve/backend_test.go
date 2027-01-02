package remoteserve_test

import (
	"github.com/sdougbrown/poo/session/remoteserve"
	"github.com/sdougbrown/poo/session/sqlite"
)

// The SQLite service satisfies the handler's backend without an adapter.
var _ remoteserve.Backend = (*sqlite.Service)(nil)
