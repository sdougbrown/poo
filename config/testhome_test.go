package config_test

import "testing"

// setHome points the home directory variables at home so os.UserHomeDir
// reads the test's directory on every platform.
func setHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}
