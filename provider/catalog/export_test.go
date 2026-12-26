package catalog

// SetDiscoveryCacheHook installs a test hook on one catalog's discovery-cache
// writes and returns a cleanup that restores the previous hook.
//
// Events: "after-probe" fires after a refresh probes, before it saves;
// "before-lock" and "after-lock" bracket the cache writer's lock.
func SetDiscoveryCacheHook(c *Catalog, hook func(event string)) func() {
	prev := c.cacheTestHook
	c.cacheTestHook = hook
	return func() { c.cacheTestHook = prev }
}
