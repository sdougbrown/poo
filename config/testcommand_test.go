package config_test

import (
	"os"
	"strconv"
)

// testCommand returns an absolute executable path the registry accepts on
// every platform.
func testCommand() string {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	return exe
}

// quotedPath returns path as a double-quoted YAML or JSON scalar, so a
// Windows path's backslashes do not read as escape sequences.
func quotedPath(path string) string {
	return strconv.Quote(path)
}
