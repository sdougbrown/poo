//go:build !unix && !windows

package catalog

// discoveryCacheLock is the non-Unix, non-Windows stub of the cross-process
// discovery cache lock. Unix builds use flock and Windows builds use
// LockFileEx; other platforms keep only the in-process writer mutex.
type discoveryCacheLock struct{}

func lockDiscoveryCache(string) (*discoveryCacheLock, error) {
	return &discoveryCacheLock{}, nil
}

func (*discoveryCacheLock) release() error { return nil }
