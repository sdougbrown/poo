// Package sync holds the sync profile.
//
// The sync profile is a stripped-back synchronous coding baseline: it offers
// the six core coding tools (bash, read, grep, history, edit, write) with
// background jobs, the built-in timer feed, saved scripts, and doom-loop
// blocking turned off by default.
package sync

import (
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/config/profile/lite"
)

// Name is the profile's name.
const Name = "sync"

// Profile returns the sync profile.
func Profile() profile.Profile {
	disabled := false
	base := lite.Profile()
	return profile.Profile{
		Name:      Name,
		Tools:     base.Tools,
		Unmatched: base.Unmatched,
		Prompt:    base.Prompt,
		Defaults: profile.Defaults{
			JobsEnabled:    &disabled,
			FeedsTimer:     &disabled,
			ScriptsEnabled: &disabled,
			DoomLoopAction: "allow",
		},
	}
}
