package session

import (
	"encoding/json"
	"time"

	"github.com/sdougbrown/poo/core"
)

// Metadata is a session's header: what its session.created record
// carries.
//
// The header is everything a loaded session needs to be the session it
// was: the profile it was created with, the models it talked to, the
// tools it was given and the binary that created it.
type Metadata struct {
	// Format is the record vocabulary the session was written in.
	Format string
	// SessionID identifies the session.
	SessionID string
	// Mode is the session's persistence mode.
	Mode Mode
	// CreatedAt is when the session was created.
	CreatedAt time.Time
	// WorkingDir is the absolute directory the session works in.
	WorkingDir string
	// Profile is the profile the session was created with.
	Profile string
	// Roles are the effective model roles, when the session names
	// them: the role and the model that filled it.
	Roles core.ModelRoles
	// SettingsHash is the hash of the settings the session was created
	// with.
	SettingsHash string
	// Tools are the tools linked into the session.
	Tools []core.ToolInfo
	// Model is the model the session talks to.
	Model core.SessionModel
	// ContextLimit is the model's context window, in tokens.
	ContextLimit int
	// ToolsMode is how the session asks for tool calls.
	ToolsMode string
	// Build names the binary that created the session.
	Build core.BuildInfo
	// Lineage names the session this one was forked from, and the record
	// the fork cut at. It is nil on a session that was not forked.
	Lineage *core.SessionLineage
}

// metadataOf reads a session's header from a log's first line.
//
// The line is the session's own header record, so the header is read
// with the core's own type: a field the core names is read as the core
// reads it.
func metadataOf(line []byte) (Metadata, error) {
	var created core.SessionCreatedRecord
	if err := json.Unmarshal(line, &created); err != nil {
		return Metadata{}, &Error{Code: CodeCorruptLog, Message: "the log does not start with a session", Err: err}
	}
	return MetadataOfRecord(&created), nil
}

// MetadataOfRecord returns the header a session's created record holds.
//
// The projection reads an existing log's header with it, and a store that
// keeps the header beside its records writes the same conversion, so the
// metadata a session is created with and the metadata a load reads are one
// header.
func MetadataOfRecord(created *core.SessionCreatedRecord) Metadata {
	return Metadata{
		Format:       created.Format,
		SessionID:    created.SessionID,
		Mode:         Mode(created.Mode),
		CreatedAt:    parseTime(created.CreatedAt),
		WorkingDir:   created.WorkingDir,
		Profile:      created.Profile,
		Roles:        created.Roles,
		SettingsHash: created.SettingsHash,
		Tools:        created.Tools,
		Model:        created.Model,
		ContextLimit: created.ContextLimit,
		ToolsMode:    string(created.ToolsMode),
		Build:        created.Build,
		Lineage:      created.Lineage,
	}
}

// Listing is what a store shows about one session.
//
// It is a projection: a summary is computed from the session's records,
// and it is not the session itself.
type Listing struct {
	// ID identifies the session.
	ID string
	// Name is the session's name, and empty when it has none. The latest
	// session.named record is its source.
	Name string
	// CreatedAt is when the session was created.
	CreatedAt time.Time
	// Mode is the session's persistence mode.
	Mode Mode
	// WorkingDir is the directory the session works in, as its header
	// recorded it.
	WorkingDir string
	// Profile is the profile the session was created with.
	Profile string
	// Build names the binary that created the session.
	Build core.BuildInfo
	// Runs is the number of runs the session had.
	Runs int
	// LastReason is the settle reason of the session's last run.
	LastReason string
	// LastRunID and LastSettledAt identify the same settled run as LastReason.
	LastRunID     string
	LastSettledAt time.Time
	// Size is the size of the session's file, in bytes.
	Size int64
	// Locked reports that a process holds the session's lock, whether it
	// is another process or the store that is listing.
	Locked bool
	// LastActivity is when the session's last record was written.
	LastActivity time.Time
	// Hibernated reports that the session's latest lifecycle record is
	// session.hibernated: the session is dormant with its wake schedule.
	Hibernated bool
	// Wakes are the absolute wake deadlines the latest session.hibernated
	// record carries. It is empty unless Hibernated.
	Wakes []core.WakeDeadline
	// lifecycle is the session's latest lifecycle state. A closed log is
	// distinguished from an ordinary inactive one through it.
	lifecycle Lifecycle
}

// Closed reports whether the session's latest lifecycle record is
// session.closed: a tombstone that refuses every load.
func (l Listing) Closed() bool { return l.lifecycle == LifecycleClosed }

// listingAlias is Listing without its methods, so listingJSON embeds the
// exported fields without recursing into MarshalJSON.
type listingAlias Listing

// listingJSON carries a listing's exported fields and the closed
// discriminator. The exported fields keep their names; a non-closed
// listing carries no discriminator.
type listingJSON struct {
	listingAlias
	Closed bool `json:"closed,omitempty"`
}

// MarshalJSON encodes the listing with its closed classification, so a
// store that carries a listing over JSON keeps Closed() across the trip.
func (l Listing) MarshalJSON() ([]byte, error) {
	return json.Marshal(listingJSON{listingAlias: listingAlias(l), Closed: l.Closed()})
}

// UnmarshalJSON decodes a listing and restores its closed
// classification, so Closed() answers the same after a round trip.
func (l *Listing) UnmarshalJSON(data []byte) error {
	var wire listingJSON
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*l = Listing(wire.listingAlias)
	switch {
	case wire.Closed:
		l.lifecycle = LifecycleClosed
	case l.Hibernated:
		l.lifecycle = LifecycleHibernated
	default:
		l.lifecycle = LifecycleOpen
	}
	return nil
}

// Projection computes the summaries of sessions.
//
// The projection is general: it computes summaries from records, and it
// is not the history projection, which pages a session's items.
type Projection struct{}

// Summarize computes the summary of a session from its header and its
// records.
func (Projection) Summarize(meta Metadata, recs []core.Record) Listing {
	scan := newScanned()
	for _, rec := range recs {
		line := summaryLine{Record: rec.Meta().Record, TS: rec.Meta().TS}
		switch r := rec.(type) {
		case *core.RunSettledRecord:
			line.Reason = string(r.Reason)
			line.RunID = r.RunID
			line.SettledAt = r.SettledAt
		case *core.SessionCreatedRecord:
			line.CreatedAt = r.CreatedAt
			line.Mode = r.Mode
			line.Build = r.Build
		case *core.SessionNamedRecord:
			line.Name = r.Name
		case *core.SessionHibernatedRecord:
			line.Wakes = r.Wakes
		}
		scan.add(line)
	}
	sum := Listing{
		ID:            meta.SessionID,
		Name:          scan.name,
		CreatedAt:     meta.CreatedAt,
		Mode:          meta.Mode,
		WorkingDir:    meta.WorkingDir,
		Profile:       meta.Profile,
		Build:         meta.Build,
		Runs:          scan.runs,
		LastReason:    scan.lastReason,
		LastRunID:     scan.lastRunID,
		LastSettledAt: scan.lastSettledAt,
		LastActivity:  scan.lastActivity,
		Hibernated:    scan.lifecycle == LifecycleHibernated,
		Wakes:         scan.wakes,
		lifecycle:     scan.lifecycle,
	}
	return sum
}

// summaryLine is what a summary reads from one record.
type summaryLine struct {
	// Record is the record's name.
	Record string `json:"record"`
	// TS is the record's timestamp.
	TS string `json:"ts"`
	// Reason is the settle reason of a run.settled record.
	Reason string `json:"reason"`
	RunID  string `json:"run_id"`
	// SettledAt is the settle time of a run.settled record, and empty
	// on a record that carries none.
	SettledAt string `json:"settled_at"`
	// CreatedAt is the creation time of a session.created record.
	CreatedAt string `json:"created_at"`
	// Mode is the persistence mode of a session.created record.
	Mode string `json:"mode"`
	// WorkingDir is the directory a session.created record names.
	WorkingDir string `json:"working_dir"`
	// Profile is the profile of a session.created record.
	Profile string `json:"profile"`
	// Build names the binary of a session.created record.
	Build core.BuildInfo `json:"build"`
	// Name is the name a session.named record set. The latest record
	// wins, so a reader folds them in order.
	Name string `json:"name"`
	// Wakes are the absolute wake deadlines a session.hibernated record
	// carries.
	Wakes []core.WakeDeadline `json:"wakes"`
}

// newScanned starts a scan at the open lifecycle: a log with no lifecycle
// record is an ordinary open session.
func newScanned() *scanned { return &scanned{lifecycle: LifecycleOpen} }

// scanned is what a summary is built from.
type scanned struct {
	// created is when the session was created.
	created time.Time
	// mode is the session's persistence mode.
	mode Mode
	// workingDir is the directory the session works in.
	workingDir string
	// profile is the profile the session was created with.
	profile string
	// build names the binary that created the session.
	build core.BuildInfo
	// name is the session's name, as the latest session.named record set
	// it.
	name string
	// runs is the number of runs the session had.
	runs int
	// lastReason is the settle reason of the session's last run.
	lastReason    string
	lastRunID     string
	lastSettledAt time.Time
	// lastActivity is when the session's last record was written.
	lastActivity time.Time
	// lifecycle is the latest lifecycle record's state.
	lifecycle Lifecycle
	// wakes are the wake deadlines of the latest session.hibernated
	// record.
	wakes []core.WakeDeadline
}

// add reads one record into the scan.
func (s *scanned) add(line summaryLine) {
	switch line.Record {
	case "session.created":
		s.created = parseTime(line.CreatedAt)
		s.mode = Mode(line.Mode)
		s.workingDir = line.WorkingDir
		s.profile = line.Profile
		s.build = line.Build
	case "run.started":
		s.runs++
	case "run.settled":
		s.lastReason = line.Reason
		s.lastRunID = line.RunID
		if line.SettledAt != "" {
			s.lastSettledAt = parseTime(line.SettledAt)
		} else {
			// A record with no settle time of its own is at the time
			// its envelope stamped.
			s.lastSettledAt = parseTime(line.TS)
		}
	case "session.named":
		// The latest record wins, and an empty name clears it.
		s.name = line.Name
	case "session.hibernated":
		s.lifecycle = LifecycleHibernated
		s.wakes = line.Wakes
	case "session.woken":
		s.lifecycle = LifecycleWoken
		s.wakes = nil
	case "session.closed":
		s.lifecycle = LifecycleClosed
		s.wakes = nil
	}
	if ts := parseTime(line.TS); ts.After(s.lastActivity) {
		s.lastActivity = ts
	}
}

// parseTime reads a record's timestamp.
//
// A record with no timestamp is at the start of time: a summary says
// what it knows, and it does not invent a time.
func parseTime(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return t
}
