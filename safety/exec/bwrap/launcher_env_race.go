//go:build unix && race

package bwrap

// raceLauncherEnv disables the race runtime's exit sleep in the race-built
// helper the sandbox re-execs. It is a fixed host-controlled entry, never a
// request value.
func raceLauncherEnv() []string { return []string{"GORACE=atexit_sleep_ms=0"} }
