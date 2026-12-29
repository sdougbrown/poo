package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	clicontract "github.com/sdougbrown/cli-contract"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire"
)

type inspectQuery struct {
	Memory     bool   `json:"memory"`
	Selector   string `json:"selector"`
	Goroutines bool   `json:"goroutines"`
	Items      bool   `json:"items"`
}

type memoryInspection struct {
	HeapBytes       uint64 `json:"heap_bytes"`
	HeapObjects     uint64 `json:"heap_objects"`
	TotalAllocBytes uint64 `json:"total_alloc_bytes"`
	StackBytes      uint64 `json:"stack_bytes"`
	IdleBytes       uint64 `json:"heap_idle_bytes"`
	ReleasedBytes   uint64 `json:"heap_released_bytes"`
	GCCycles        uint32 `json:"gc_cycles"`
}

type processInspection struct {
	Memory     *memoryInspection `json:"memory,omitempty"`
	PID        int               `json:"pid"`
	At         time.Time         `json:"at"`
	Sessions   []core.Inspection `json:"sessions"`
	Goroutines []string          `json:"goroutines,omitempty"`
}

func openInspector(fleet *wire.Fleet, prefix string, stderr io.Writer) func() {
	_, closeSocket, err := listenLocal("inspect", func(_ context.Context, conn net.Conn) {
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		var q inspectQuery
		if json.NewDecoder(io.LimitReader(conn, 8192)).Decode(&q) != nil {
			return
		}
		p := processInspection{PID: os.Getpid(), Sessions: fleet.Inspect()}
		p.At = time.Now().UTC()
		p.Sessions = slices.DeleteFunc(p.Sessions, func(s core.Inspection) bool {
			return q.Selector != "" && !strings.HasPrefix(s.SessionID, q.Selector) && s.WorkingDir != q.Selector && filepath.Base(s.WorkingDir) != q.Selector
		})
		slices.SortFunc(p.Sessions, func(a, b core.Inspection) int { return strings.Compare(a.SessionID, b.SessionID) })
		if !q.Items {
			for _, s := range p.Sessions {
				for i := range s.Requests {
					s.Requests[i].Sent = nil
				}
			}
		}
		if q.Memory && len(p.Sessions) > 0 {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			p.Memory = &memoryInspection{HeapBytes: m.HeapAlloc, HeapObjects: m.HeapObjects, TotalAllocBytes: m.TotalAlloc, StackBytes: m.StackInuse, IdleBytes: m.HeapIdle, ReleasedBytes: m.HeapReleased, GCCycles: m.NumGC}
		}
		if q.Goroutines && len(p.Sessions) > 0 {
			p.Goroutines = goroutineFunctions()
		}
		json.NewEncoder(conn).Encode(p)
	})
	if err != nil {
		fmt.Fprintf(stderr, "%s: warning: inspect disabled: %v\n", prefix, err)
		return func() {}
	}
	return closeSocket
}

// Keep function names only. A textual stack dump includes arguments and paths.
func goroutineFunctions() []string {
	records := make([]runtime.StackRecord, 1024)
	n, ok := runtime.GoroutineProfile(records)
	if !ok {
		return []string{fmt.Sprintf("%d goroutines (over snapshot limit)", n)}
	}
	var stacks []string
	for _, record := range records[:n] {
		frames := runtime.CallersFrames(record.Stack())
		var names []string
		for len(names) < 24 {
			frame, more := frames.Next()
			names = append(names, frame.Function)
			if !more {
				break
			}
		}
		stacks = append(stacks, strings.Join(names, " <- "))
	}
	return stacks
}

func inspectCommand(stdout io.Writer) *clicontract.Command {
	return &clicontract.Command{
		Name: "inspect", Short: "Show where live local sessions are waiting",
		Long: `Read a snapshot from each running poo serve or poo server.
Select by session ID prefix, working directory or project directory name.
With --watch --json, each line is a new array of process snapshots.`,
		Positionals: []clicontract.Positional{{Name: "session-or-project"}},
		Flags: []clicontract.Flag{
			{Name: "json", Kind: clicontract.Bool, Usage: "Print JSON"},
			{Name: "watch", Kind: clicontract.Bool, Usage: "Repeat every second until interrupted"},
			{Name: "items", Kind: clicontract.Bool, Usage: "Include each request's size, hash and last items, without their content"},
			{Name: "memory", Kind: clicontract.Bool, Usage: "Include process-wide Go memory and garbage collection counters"},
			{Name: "goroutines", Kind: clicontract.Bool, Usage: "Include process-wide goroutine function stacks"},
		},
		Handle: func(ctx context.Context, inv clicontract.Invocation, stderr io.Writer) (any, error) {
			ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			defer stop()
			q := inspectQuery{Memory: inv.Bools["memory"], Goroutines: inv.Bools["goroutines"], Items: inv.Bools["items"]}
			if len(inv.Args) > 0 {
				q.Selector = inv.Args[0]
			}
			if err := inspect(ctx, q, inv.Bools["json"], inv.Bools["watch"], stdout); err != nil && ctx.Err() == nil {
				fmt.Fprintf(stderr, "poo inspect: %v\n", err)
				return exit{operationalExitCode}, nil
			}
			return exit{}, nil
		},
	}
}

var errNoSessions = errors.New("no matching live sessions; start or restart poo serve or poo server with inspection support")

func retryInspection(err error) bool {
	return errors.Is(err, errNoSessions) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, context.DeadlineExceeded)
}

func inspect(ctx context.Context, q inspectQuery, asJSON, watch bool, out io.Writer) error {
	root, err := config.UserConfigDir()
	if err != nil {
		return err
	}
	for {
		rows, err := inspectProcesses(ctx, filepath.Join(root, "inspect"), q)
		switch {
		case watch && retryInspection(err):
			err = nil
		case err != nil:
			return err
		case asJSON:
			err = json.NewEncoder(out).Encode(rows)
		default:
			var text strings.Builder
			for _, p := range rows {
				p.render(&text)
			}
			_, err = io.WriteString(out, text.String())
		}
		if err != nil || !watch {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func inspectProcesses(ctx context.Context, root string, q inspectQuery) ([]processInspection, error) {
	dirs, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var rows []processInspection
	var failure error
	for _, dir := range dirs {
		info, err := dir.Info()
		if err != nil || !info.IsDir() {
			continue
		}
		part := filepath.Join(root, dir.Name())
		if !serverOwned(part, info) || !serverDirPrivate(part, info) {
			continue
		}
		p, err := readInspection(ctx, filepath.Join(part, "wire.sock"), q)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
				continue
			}
			if failure == nil || retryInspection(failure) {
				failure = err
			}
			continue
		}
		if len(p.Sessions) > 0 {
			rows = append(rows, p)
		}
	}
	if len(rows) == 0 {
		if failure != nil {
			return nil, failure
		}
		return nil, errNoSessions
	}
	return rows, nil
}

func readInspection(ctx context.Context, path string, q inspectQuery) (p processInspection, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, "unix", path)
	if err != nil {
		return p, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err = json.NewEncoder(conn).Encode(q); err == nil {
		err = json.NewDecoder(io.LimitReader(conn, 8<<20)).Decode(&p)
	}
	return p, err
}

func (p processInspection) render(w io.Writer) {
	age := func(at time.Time) string {
		if at.IsZero() {
			return "never"
		}
		return p.At.Sub(at).Round(time.Millisecond).String() + " ago"
	}
	for _, s := range p.Sessions {
		fmt.Fprintf(w, "%s %q  pid=%d run=%s model=%q\n", s.SessionID, s.WorkingDir, p.PID, s.RunID, s.Model)
		fmt.Fprintf(w, "  state=%s wait=%s (%s) pending=%v permissions=%d\n", s.State, s.Wait, age(s.Since), s.PendingInputs, s.PendingPermissions)
		for _, tool := range s.Tools {
			fmt.Fprintf(w, "  tool=%q started=%s", tool.Tool, age(tool.StartedAt))
			if tool.JobID != "" {
				fmt.Fprintf(w, " job=%s", tool.JobID)
			}
			fmt.Fprintln(w)
		}
		for _, r := range s.Requests {
			fmt.Fprintf(w, "  turn=%d %s started=%s attempt=%d HTTP=%d", r.Turn, r.Outcome, age(r.StartedAt), r.Attempt, r.Status)
			if r.RequestID != "" {
				fmt.Fprintf(w, " request_id=%q", r.RequestID)
			}
			fmt.Fprintln(w)
			fmt.Fprintf(w, "    bytes=%d (%s) events=%d (%s) output=%d %s (%s)\n", r.Bytes, age(r.LastByte), r.Events, age(r.LastEvent), r.Outputs, r.OutputKind, age(r.LastOutput))
			if r.Attempt > 0 {
				fmt.Fprintf(w, "    idle=%s progress=%s", r.IdleTimeout, r.ProgressTimeout)
				if !r.Deadline.IsZero() {
					fmt.Fprintf(w, " deadline=%s", r.Deadline.Format(time.RFC3339))
				}
				fmt.Fprintln(w)
			}
			if m := r.Sent; m != nil {
				fmt.Fprintf(w, "    sent items=%d bytes=%d hash=%s\n", m.Items, m.Bytes, m.Hash)
				for _, item := range m.Tail {
					fmt.Fprintf(w, "      type=%q role=%q phase=%q bytes=%d hash=%s\n", item.Type, item.Role, item.Phase, item.Bytes, item.Hash)
				}
			}
		}
		fmt.Fprint(w, "  recent:")
		for _, t := range s.Transitions[max(0, len(s.Transitions)-8):] {
			fmt.Fprintf(w, " %s %s", t.At.Format("15:04:05Z"), t.Phase)
		}
		fmt.Fprintln(w)
	}
	if m := p.Memory; m != nil {
		const mib = 1 << 20
		fmt.Fprintf(w, "  memory pid=%d heap=%.1fMiB objects=%d total_alloc=%.1fMiB gc_cycles=%d\n", p.PID, float64(m.HeapBytes)/mib, m.HeapObjects, float64(m.TotalAllocBytes)/mib, m.GCCycles)
		fmt.Fprintf(w, "    stacks=%.1fMiB heap_idle=%.1fMiB heap_released=%.1fMiB\n", float64(m.StackBytes)/mib, float64(m.IdleBytes)/mib, float64(m.ReleasedBytes)/mib)
	}
	for _, stack := range p.Goroutines {
		fmt.Fprintf(w, "  goroutine: %s\n", stack)
	}
}
