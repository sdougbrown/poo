package config_test

import "os"

// testCommand returns an absolute executable path the registry accepts on
// every platform.
func testCommand() string {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	return exe
}
