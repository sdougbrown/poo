package tui

import (
	"fmt"
	"io"
	"os"
	"text/tabwriter"
)

// Doctor runs the interface's startup queries against the terminal, then
// prints what answered and what falls back. It starts no server and draws no
// interface, and it returns zero whatever the terminal said: the report is
// the answer.
func Doctor(opts Options) int {
	in, out := opts.streams()
	a := probeTerminal(in, out, os.Getenv, wallClock{}, opts.Mouse)
	a.report(out)
	return 0
}

// report prints the adapter: the terminal, the route the title and the
// clipboard take, mouse capture, and each query with the bytes it asked, what
// answered, and what the interface does as a result.
func (a *adapter) report(w io.Writer) {
	term := a.term
	if term == "" {
		term = "(unset)"
	}
	fmt.Fprintf(w, "terminal: TERM=%s\n", term)
	if a.unasked != "" {
		fmt.Fprintf(w, "  nothing was asked: %s\n", a.unasked)
	}
	if a.tmux {
		fmt.Fprintln(w, "tmux: TMUX is set: the title and the clipboard go through tmux passthrough")
		fmt.Fprintln(w, "  tmux drops them unless allow-passthrough is on")
	} else {
		fmt.Fprintln(w, "tmux: TMUX is unset: the title and the clipboard go to the terminal as they are")
	}
	if a.mouse {
		fmt.Fprintln(w, "mouse: captured; --mouse=false leaves it to the terminal")
	} else {
		fmt.Fprintln(w, "mouse: not captured (--mouse=false)")
	}
	fmt.Fprintln(w, "attachments: a pasted path to a file on this machine attaches it; one outside the working directory is copied into attachments/")
	if a.ssh {
		fmt.Fprintln(w, "  SSH_CONNECTION is set: a file dragged in from the machine you ssh from is not here, so its path pastes as text")
	}
	fmt.Fprintf(w, "queries: each waits at most %s\n", queryTimeout)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  query\tasked\tanswer\tresult")
	for _, q := range a.queries {
		answer := q.answer
		switch {
		case a.unasked != "":
			answer = "not asked"
		case answer == "":
			answer = "none"
		}
		fmt.Fprintf(tw, "  %s\t%q\t%s\t%s\n", q.name, q.seq, answer, q.effect)
	}
	_ = tw.Flush()
}
