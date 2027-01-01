//go:build race

package remote_test

// raceEnv disables the race runtime's one-second exit sleep for the helper
// process bwrap re-execs from this test binary. Without it every successful
// sandbox exit adds that sleep to a contained Bash call.
func raceEnv() []string { return []string{"GORACE=atexit_sleep_ms=0"} }
