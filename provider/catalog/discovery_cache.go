package catalog

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// cacheVersion is the version of the cache file's format.
//
// A file with another version is ignored: the catalog reads it as
// empty and probes the endpoints again.
const cacheVersion = 1

// discoveryLockName is the sibling lock file every discovery-cache writer
// shares in a state directory. It is never removed or renamed: the cache
// itself is replaced by rename, so locking discovery.json would let two
// writers lock different inodes of the same file.
const discoveryLockName = "discovery.lock"

// discoveryCacheWriteMu serializes discovery-cache writers in this process
// before they take the cross-process lock file.
//
// Every writer takes this mutex first and the discovery.lock file lock
// second, and releases them in the reverse order. The process mutex is
// needed beside the file lock because flock is per-process on some
// platforms, so goroutines in one process cannot rely on the file lock
// alone to exclude each other.
var discoveryCacheWriteMu sync.Mutex

// cacheFile is the on-disk shape of the discovery cache.
//
// The file holds what the endpoints reported and when they reported it,
// so a catalog that cannot reach an endpoint still knows what the
// endpoint served.
type cacheFile struct {
	// Version is the format's version.
	Version int `json:"version"`
	// FetchedAt is when the probes ran.
	FetchedAt time.Time `json:"fetched_at"`
	// Endpoints holds each endpoint's result, by endpoint name.
	Endpoints map[string]cacheEndpoint `json:"endpoints"`
}

// cacheEndpoint is one endpoint's cached result.
type cacheEndpoint struct {
	// FetchedAt is when the endpoint was probed.
	FetchedAt time.Time `json:"fetched_at"`
	// Shape names the shape that answered.
	Shape string `json:"shape,omitempty"`
	// Models are the models the endpoint reported, by id.
	Models map[string]Discovered `json:"models"`
}

// cache is the discovery cache on disk.
type cache struct {
	// path is the cache file's path.
	path string
	// ttl is how long a cached result stays fresh.
	ttl time.Duration
	// now reads the clock.
	now func() time.Time
	// hook observes discovery-cache writer steps in tests.
	hook func(string)
}

// cache returns the catalog's discovery cache.
func (c *Catalog) cache() *cache {
	return &cache{
		path: cachePath(c.opts.StateDir),
		ttl:  c.discoveryTTL(),
		now:  time.Now,
		hook: c.cacheTestHook,
	}
}

// discoveryTTL returns how long a cached result stays fresh.
func (c *Catalog) discoveryTTL() time.Duration {
	if c.opts.DiscoveryTTL > 0 {
		return c.opts.DiscoveryTTL
	}
	return DefaultDiscoveryTTL
}

// load reads the cache.
//
// A cache that is not there, or that holds another version, reads as an
// empty cache: the catalog probes the endpoints again.
func (c *cache) load() (*cacheFile, error) {
	data, err := os.ReadFile(c.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("catalog: reading the discovery cache: %w", err)
	}
	var file cacheFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("catalog: the discovery cache is not readable: %w", err)
	}
	if file.Version != cacheVersion {
		return nil, nil
	}
	return &file, nil
}

// save merges a refresh's endpoint results into the latest cache on disk.
//
// The latest file is loaded and rewritten while holding the cache writer
// locks, so a concurrent writer that publishes another endpoint between this
// writer's probe and its save keeps its result. The file is written beside
// its target and renamed into place, the way the codebase's other durable
// files are written: a reader on another goroutine — a session build reading
// while a reprobe saves — sees the old file or the new one, never a torn one.
func (c *cache) save(at time.Time, updated map[string]cacheEndpoint, removed map[string]bool) error {
	return c.withLock(func() error {
		file, loadErr := c.load()
		if loadErr != nil {
			// A cache that cannot be read is replaced as an empty one: leaving
			// the unreadable file in place would block every future write.
			file = &cacheFile{Version: cacheVersion}
		}
		if file == nil {
			file = &cacheFile{Version: cacheVersion}
		}
		if file.Endpoints == nil {
			file.Endpoints = make(map[string]cacheEndpoint)
		}
		file.FetchedAt = at
		for name, result := range updated {
			file.Endpoints[name] = result
		}
		for name := range removed {
			delete(file.Endpoints, name)
		}
		return c.write(*file)
	})
}

// saveUpdates leaves results outside the scoped probe untouched.
func (c *cache) saveUpdates(at time.Time, updated map[string]cacheEndpoint) error {
	return c.save(at, updated, nil)
}

// withLock runs fn while holding the in-process writer mutex and then the
// cross-process lock file, and releases the file lock before the mutex.
func (c *cache) withLock(fn func() error) (err error) {
	if c.hook != nil {
		c.hook("before-lock")
	}
	discoveryCacheWriteMu.Lock()
	defer discoveryCacheWriteMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return fmt.Errorf("catalog: creating the state directory: %w", err)
	}
	held, err := lockDiscoveryCache(cacheLockPath(c.path))
	if err != nil {
		return err
	}
	if c.hook != nil {
		c.hook("after-lock")
	}
	defer func() {
		if releaseErr := held.release(); err == nil {
			err = releaseErr
		}
	}()
	return fn()
}

// cacheLockPath returns the sibling lock file for a discovery cache path.
func cacheLockPath(path string) string {
	return filepath.Join(filepath.Dir(path), discoveryLockName)
}

func (c *cache) write(file cacheFile) error {
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("catalog: the discovery cache is not writable: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return fmt.Errorf("catalog: creating the state directory: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(c.path), ".discovery-*")
	if err != nil {
		return fmt.Errorf("catalog: writing the discovery cache: %w", err)
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("catalog: writing the discovery cache: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("catalog: writing the discovery cache: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("catalog: writing the discovery cache: %w", err)
	}
	if err := os.Rename(tmp, c.path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("catalog: writing the discovery cache: %w", err)
	}
	return nil
}

// fresh returns an endpoint's cached models, when the cache is still
// fresh.
//
// A cache that holds no result for the endpoint is not fresh, and an
// endpoint that was probed a long time ago is not fresh either.
func (c *cache) fresh(cached *cacheFile, endpoint string) (map[string]Discovered, string, time.Time, bool) {
	if cached == nil {
		return nil, "", time.Time{}, false
	}
	entry, ok := cached.Endpoints[endpoint]
	if !ok || c.now().Sub(entry.FetchedAt) >= c.ttl {
		return nil, "", time.Time{}, false
	}
	return entry.Models, entry.Shape, entry.FetchedAt, true
}

// stale returns an endpoint's cached models, however old they are.
//
// This is the one rule both readers use — the build's whole-cache layer (cache.layer) and
// a refresh's fallback for a probe that failed — so an entry with no models is no answer
// to either.
func (c *cache) stale(cached *cacheFile, endpoint string) (map[string]Discovered, string, time.Time, bool) {
	if cached == nil {
		return nil, "", time.Time{}, false
	}
	entry, ok := cached.Endpoints[endpoint]
	if !ok || len(entry.Models) == 0 {
		return nil, "", time.Time{}, false
	}
	return entry.Models, entry.Shape, entry.FetchedAt, true
}

// layer returns the layer the cache holds for the named endpoints.
//
// It is the build's whole-cache read, built by asking stale per endpoint — the one
// "what does the cache hold for this endpoint" rule — so the empty-result skip and the
// bookkeeping live in one place, and a build and a refresh cannot read the cache
// differently.
func (c *cache) layer(cached *cacheFile, endpoints []string) *discovery {
	found := &discovery{
		models:  map[string]map[string]Discovered{},
		shapes:  map[string]string{},
		fetched: map[string]time.Time{},
	}
	for _, name := range endpoints {
		if models, shape, fetchedAt, ok := c.stale(cached, name); ok {
			found.models[name] = models
			found.shapes[name] = shape
			found.fetched[name] = fetchedAt
		}
	}
	return found
}

// cachePath returns the path of the discovery cache.
//
// The cache lives in the state directory, under the poo directory: the
// state directory is the user's own, and the cache is poo's.
func cachePath(stateDir string) string {
	if stateDir == "" {
		stateDir = defaultStateDir()
	}
	return filepath.Join(stateDir, "poo", "discovery.json")
}

// StateRootEnv is the environment variable the state root is read from.
//
// The discovery cache lives under the state root, so a test that isolates the root must
// spell this name the way this package reads it: pootest holds the same name beside this
// one, and settings_test.go there holds the two together.
const StateRootEnv = "XDG_STATE_HOME"

// defaultStateDir returns the user's state directory.
//
// The state directory is the one the XDG specification names, and the
// cache directory is the fallback: a system without a state directory
// still has one.
func defaultStateDir() string {
	if dir := os.Getenv(StateRootEnv); dir != "" {
		return dir
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state")
	}
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return dir
	}
	return "."
}
