//go:build !unix

package catalog

// discoveryCacheLock is the non-Unix stub of the cross-process discovery
// cache lock. Unix builds use flock; this platform keeps only the in-process
// writer mutex.
type discoveryCacheLock struct{}

func lockDiscoveryCache(string) (*discoveryCacheLock, error) {
	return &discoveryCacheLock{}, nil
}

func (*discoveryCacheLock) release() error { return nil }
