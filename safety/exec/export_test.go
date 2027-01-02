package exec

// ScrubEnvWithNameSemanticsForTest runs the environment scrub with the
// platform's variable-name matching rule overridden, so tests can check
// Windows case-insensitivity on any platform.
func ScrubEnvWithNameSemanticsForTest(base []string, scrub Scrub, foldNames bool) []string {
	return scrubEnv(base, scrub, foldNames)
}
