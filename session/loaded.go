package session

import "github.com/sdougbrown/poo/core"

// Loaded is what a load found.
//
// The records are the session's, in order, after the recovery: a caller
// rebuilds the session from them.
type Loaded struct {
	// ID identifies the session.
	ID string
	// Metadata is the session's header: the profile it was created
	// with, the models it talked to, the tools it was given and the
	// binary that created it.
	Metadata Metadata
	// Records are the session's records, in order.
	Records []core.Record
	// RecoveredTail reports that the log's last line was cut short and
	// the file was truncated.
	RecoveredTail bool
	// Jobs are the job results that were never delivered, in
	// completion order. The restore queues them again: a job's outcome
	// is a fact the model must see.
	Jobs []core.JobResult
	// Continuation is what a durable session does next: the run's
	// continuation plan, and the work the continuation resumes.
	//
	// It is nil for a logged or ephemeral session, which settles its
	// pending operations instead of continuing them, and for a durable
	// session with nothing to continue.
	Continuation *ContinuationPlan
	// Warnings report what changed since the session was written: a
	// different build, different settings, or a lease taken over from
	// an earlier owner. The records are still readable.
	Warnings []string
}
