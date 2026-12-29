// Package sync holds the sync profile.
//
// The sync profile is a stripped-back synchronous coding baseline: it offers
// the six core coding tools (bash, read, grep, history, edit, write) with
// background jobs, the built-in timer feed, saved scripts, and doom-loop
// blocking turned off by default.
package sync

import (
	_ "embed"

	"github.com/sdougbrown/poo/config/profile"
)

// Name is the profile's name.
const Name = "sync"

//go:embed prompt.md
var promptText string

// Profile returns the sync profile.
func Profile() profile.Profile {
	disabled := false
	return profile.Profile{
		Name:      Name,
		Tools:     []string{"bash", "read", "grep", "history", "edit", "write"},
		Unmatched: "allow",
		Prompt:    promptText,
		Defaults: profile.Defaults{
			JobsEnabled:    &disabled,
			FeedsTimer:     &disabled,
			ScriptsEnabled: &disabled,
			DoomLoopAction: "allow",
		},
	}
}
