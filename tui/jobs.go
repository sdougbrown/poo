package tui

import (
	"fmt"
	"sort"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The row kinds the jobs panel lists.
const (
	// rowJob is a background job.
	rowJob = "job"
	// rowFeed is a feed instance.
	rowFeed = "feed"
)

// jobRow is one line of the jobs panel.
type jobRow struct {
	// ID is the job id a cancel names, empty for a feed row.
	ID string
	// Kind is rowJob or rowFeed.
	Kind string
	// Label is what the row names.
	Label string
	// Status is what the row is doing.
	Status string
	// Age is how long the job has run, empty for a feed row: a feed reports
	// its status, not its start.
	Age string
	// Cancel says the row is a job a cancel would stop.
	Cancel bool
}

// jobsPanel is the jobs panel's own state: whether it is open and which row is
// selected.
type jobsPanel struct {
	// open says the panel draws over the transcript.
	open bool
	// selected is the index of the selected row.
	selected int
}

// rows returns the panel's rows: every job, then every feed.
//
// The order is the jobs by start time and then the feeds by name, so a row does
// not move under the selection as revisions arrive. A job's row outlives the
// job, so an ended row stays and says it ended.
func rows(state client.State, now time.Time) []jobRow {
	out := make([]jobRow, 0, len(state.Jobs)+len(state.Feeds))
	ids := make([]string, 0, len(state.Jobs))
	for id := range state.Jobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		left, right := state.Jobs[ids[i]], state.Jobs[ids[j]]
		if left.StartedAt != right.StartedAt {
			return left.StartedAt < right.StartedAt
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids {
		job := state.Jobs[id]
		out = append(out, jobRow{
			ID:     id,
			Kind:   rowJob,
			Label:  sanitizeLine(job.Tool),
			Status: job.Status,
			Age:    age(job.StartedAt, now),
			Cancel: jobActive(job.Status),
		})
	}
	names := make([]string, 0, len(state.Feeds))
	for id := range state.Feeds {
		names = append(names, id)
	}
	sort.Slice(names, func(i, j int) bool {
		left, right := state.Feeds[names[i]], state.Feeds[names[j]]
		if left.Name != right.Name {
			return left.Name < right.Name
		}
		return names[i] < names[j]
	})
	for _, id := range names {
		feed := state.Feeds[id]
		out = append(out, jobRow{
			Kind:   rowFeed,
			Label:  sanitizeLine(feed.Name),
			Status: feedStatus(feed),
		})
	}
	return out
}

// jobActive reports a job a cancel would stop: the work is alive, whether it
// runs, waits for a restart, or waits for its filter to release it.
func jobActive(status string) bool {
	switch status {
	case "running", "restarting", "suspended":
		return true
	}
	return false
}

// feedStatus is what a feed's row says: its status, and the target it feeds.
func feedStatus(feed protocol.LiveFeed) string {
	status := feed.Status
	if len(feed.Target) > 0 {
		status += " → " + feed.Target[0]
	}
	return status
}

// age is how long ago a timestamp is, at the granularity a row shows.
func age(started string, now time.Time) string {
	if started == "" {
		return ""
	}
	at, err := time.Parse(time.RFC3339, started)
	if err != nil {
		return ""
	}
	d := now.Sub(at)
	switch {
	case d < 0:
		return ""
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}

// lines renders the panel at a width.
func (p *jobsPanel) lines(rows []jobRow, width, height int) []string {
	const header = " jobs and feeds — x cancels a job, esc closes "
	out := []string{header}
	if len(rows) == 0 {
		out = append(out, "  nothing is running")
		return out
	}
	if p.selected >= len(rows) {
		p.selected = len(rows) - 1
	}
	if p.selected < 0 {
		p.selected = 0
	}
	for i, row := range rows {
		if len(out) >= height && height > 0 {
			break
		}
		marker := "  "
		if i == p.selected {
			marker = "❯ "
		}
		line := fmt.Sprintf("%s%-8s %-10s %s", marker, row.Kind, row.Status, row.Label)
		if row.Age != "" {
			line += "  " + row.Age
		}
		out = append(out, sanitizeLine(line))
	}
	return out
}

// move changes the selection by delta within the rows.
func (p *jobsPanel) move(delta, count int) {
	if count == 0 {
		p.selected = 0
		return
	}
	p.selected = (p.selected + delta + count) % count
}

// selectedRow returns the row the panel points at.
func (p *jobsPanel) selectedRow(rows []jobRow) (jobRow, bool) {
	if p.selected < 0 || p.selected >= len(rows) {
		return jobRow{}, false
	}
	return rows[p.selected], true
}
