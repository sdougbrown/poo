// Package lite holds the lite profile.
//
// The lite profile sits between search and code: it edits files and runs
// bash, without the network, patch, codemode, or codegraph tools the code
// profile adds.
//
// The profile allows every side-effecting call no rule covers, matching
// the code and search profiles.
package lite

import (
	_ "embed"

	"github.com/sdougbrown/poo/config/profile"
)

// Name is the profile's name.
const Name = "lite"

// promptText is the profile's own prompt section, as the model reads it.
//
//go:embed prompt.md
var promptText string

// Profile returns the lite profile.
//
// The job tools are not named: the core adds them on its own whenever a
// linked tool may run in the background, and bash does.
func Profile() profile.Profile {
	return profile.Profile{
		Name:      Name,
		Tools:     []string{"bash", "read", "grep", "history", "edit", "write"},
		Unmatched: "allow",
		Prompt:    promptText,
	}
}
