package config_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/pootest"
)

// workspaceFeedRunning is an MCP handle for a server that advertises
// resource subscriptions, without starting a process or a client.
type workspaceFeedRunning struct {
	starts atomic.Int32
}

func (r *workspaceFeedRunning) Close() error { return nil }

func (r *workspaceFeedRunning) Servers() []config.MCPServer { return nil }

func (r *workspaceFeedRunning) Subscribes(string) bool { return true }

func (r *workspaceFeedRunning) ResourceFeed(string, string) core.FeedRunner {
	return func(context.Context, core.FeedIO) error {
		r.starts.Add(1)
		return nil
	}
}

func (r *workspaceFeedRunning) Offered() []cli.Offered { return nil }

// TestMCPResourceFeedScriptFilterRefusesWithoutRestart covers an MCP
// script-filter feed under a remote workspace default. The session starts
// the automatic feed once and refuses it before the resource runner or
// filter process. The refusal names the feed and workspace, schedules no
// restart, and leaves no listed job behind.
func TestMCPResourceFeedScriptFilterRefusesWithoutRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the filter sentinel is a shell script without a Windows launcher")
	}
	local := t.TempDir()
	sentinel := filepath.Join(local, "filter-started")
	script := filepath.Join(t.TempDir(), "filter.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf started > '"+sentinel+"'\ncat\n"), 0o700); err != nil {
		t.Fatalf("writing the filter sentinel: %v", err)
	}
	manifest := mcpFeedManifest(t, "/bin/true", map[string]any{
		"inbox": resourceFeedDecl(theInboxURI, "The fixture's queued messages, filtered.", "wake",
			map[string]any{"command": []string{script}}),
	})
	document := theModelSettings + fmt.Sprintf("mcp:\n  paths: [%q]\n  defaults: false\n", manifest) +
		theSessionDir(t) + `
workspaces:
  remotes:
    api:
      address: unix:///tmp/poo-api.sock
      credential_env: POO_WS_KEY
  default: api
` + theMCPProfile("picky", "fixture")
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	running := &workspaceFeedRunning{}
	opts := workspaceBuildOptions(settings, local, unusedWorkspaceDialer)
	opts.MCPLauncher = func(context.Context, config.MCPLaunchSelection) (config.MCPRunning, error) {
		return running, nil
	}
	built, err := config.Build(opts)
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	defer built.Store.Close()
	built.Options.Transport = pootest.NewTransport(pootest.Turn{Text: "ack"})

	sess, err := built.CreateSession(context.Background(), built.Store, theCreatedRecord("picky", local))
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	var ends []*core.FeedEndedRecord
	waitUntil(t, "the refused MCP feed attempt to end", func() bool {
		records, err := built.Store.ReadRecords(context.Background())
		if err != nil {
			return false
		}
		ends = nil
		for _, rec := range records {
			if ended, ok := rec.(*core.FeedEndedRecord); ok && ended.Feed == "inbox" {
				ends = append(ends, ended)
			}
		}
		return len(ends) >= 1
	})
	if len(ends) != 1 {
		t.Fatalf("the MCP feed wrote %d feed.ended records, want 1", len(ends))
	}
	if ends[0].Outcome != core.FeedFailed {
		t.Errorf("the attempt ended %q, want %q", ends[0].Outcome, core.FeedFailed)
	}
	for _, want := range []string{core.FeedsToolName, `"inbox"`, `"api"`} {
		if !strings.Contains(ends[0].Error, want) {
			t.Errorf("the refusal %q does not name %q", ends[0].Error, want)
		}
	}
	if ends[0].RestartInMS != 0 {
		t.Errorf("the refused attempt schedules a restart in %dms, want none", ends[0].RestartInMS)
	}
	if got := running.starts.Load(); got != 0 {
		t.Errorf("the MCP resource runner started %d time(s), want none", got)
	}
	if _, err := os.Stat(sentinel); err == nil {
		t.Error("the MCP script filter process started")
	}
	if jobs := sess.Jobs(); len(jobs) != 0 {
		t.Errorf("the refused MCP feed is still listed as a job: %+v", jobs)
	}
}
