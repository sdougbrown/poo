package bash

// ChildEnv exposes childEnv to the tests that check the environment a
// call builds, without running a command to see one.
func (t *Tool) ChildEnv(base []string) []string { return t.childEnv(base) }
