//go:build unix

package exec

// BashPath returns the bash executable poo runs commands with.
func BashPath() string { return "/bin/bash" }
