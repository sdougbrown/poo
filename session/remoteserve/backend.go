// Package remoteserve hosts the remote session store service over
// HTTP(S).
//
// The service speaks one JSON envelope. It authenticates every request
// before routing and before any backend call, bounds request bodies,
// and validates session ids before the backend. Shutdown is graceful.
//
// The package carries no SQL and no store of its own: a Backend
// implementation, such as the SQLite service, owns the persistence.
package remoteserve

import (
	"context"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// Backend is the store a Server serves.
//
// The methods match *sqlite.Service structurally. Plain parameters and
// session and core types keep the SQLite service free of an adapter, and
// it does not import this package.
type Backend interface {
	Create(ctx context.Context, header []byte, ownerID string, pid int, host string, ttl time.Duration) (token string, expiresAt time.Time, warning string, err error)
	Acquire(ctx context.Context, id, ownerID string, pid int, host string, ttl time.Duration) (token string, expiresAt time.Time, warning string, err error)
	Renew(ctx context.Context, id, token string, ttl time.Duration) (time.Time, error)
	Release(ctx context.Context, id, token string) error
	AppendBatch(ctx context.Context, id, token, batchID string, firstSeq int64, lines [][]byte) (int64, error)
	ReadRecordsFrom(ctx context.Context, id string, fromSeq int64) ([][]byte, error)
	Metadata(ctx context.Context, id string) (session.Metadata, error)
	List(ctx context.Context) ([]session.Listing, error)
	Prune(ctx context.Context, policy session.Policy) (*session.PruneResult, error)
	Fork(ctx context.Context, id string, atSeq int64, build core.BuildInfo) (session.Metadata, error)
	Discard(ctx context.Context, id string) error
}
