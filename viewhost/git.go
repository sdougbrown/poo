package viewhost

import (
	"github.com/sdougbrown/poo/internal/gitstatus"
)

// GitRunner runs git with argv in dir and returns its standard output.
//
// The binary backs it with the executor and the scrubbed environment a
// session's tools get, so the host's read of a repository runs where and as
// the session's own commands do. The context bounds the run: a runner stops
// the command when it ends. The read itself is the shared git reader's
// (internal/gitstatus), the one every door's footer reads.
type GitRunner = gitstatus.Runner
