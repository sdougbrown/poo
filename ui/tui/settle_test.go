package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestProviderFailureInLiveTranscript(t *testing.T) {
	const hostile = "sk-secret\nforged line\x1b]52;c;YQ==\a"
	failure := func(kind string, status int, code string) protocol.SettleDetail {
		return protocol.SettleDetail{
			Source: "provider:" + kind, Text: hostile,
			Provider: &protocol.ProviderDetail{Kind: kind, Status: status, Code: code, ResetsAt: hostile},
		}
	}
	for _, tc := range []struct {
		name, reason string
		detail       any
		want         string
	}{
		{"expired Claude session", "provider_error", failure("auth_failed", 0, "claude_oauth_expired"), "Claude Code session expired; run claude auth login in another terminal, then retry here"},
		{"expired token", "provider_error", failure("auth_failed", 401, "token_expired"), "token expired (HTTP 401); refresh with the tool that manages your credentials"},
		{"other authentication failure", "provider_error", failure("auth_failed", 401, "token_expired"+hostile), "authentication failed (HTTP 401); check your credentials"},
		{"quota", "provider_limit", failure("usage_limit", 429, hostile), "quota exhausted (HTTP 429); check your usage limits"},
		{"throttle", "provider_limit", failure("rate_limited", 429, hostile), "rate limited (HTTP 429); try again later"},
		{"billing", "provider_limit", failure("plan_inactive", 402, hostile), "plan inactive (HTTP 402); check billing"},
		{"context", "context_exhausted", failure("context_length", 400, hostile), "context window (HTTP 400)"},
		{"network", "provider_error", failure("network", 600, hostile), "network error"},
		{"unknown kind", "provider_error", failure(hostile, 401, "token_expired"), ""},
		{"other settle", "cancelled", failure("auth_failed", 401, "token_expired"), ""},
		{"missing", "provider_error", nil, ""},
		{"malformed", "provider_error", map[string]any{"provider": hostile}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := openTestModel(t, &fakeServer{t: t}, nil)
			size(t, m, 55, 24)
			feed(m, eventMsg{event: protocol.Event{Type: "run.settled", Payload: map[string]any{
				"reason": tc.reason, "detail": tc.detail,
			}}})
			raw := m.render()
			frame := ansi.Strip(raw)
			_, rest, found := strings.Cut(frame, "the run settled: "+tc.reason)
			line, _, _ := strings.Cut(rest, "\n")
			if !found || !strings.Contains(strings.Join(strings.Fields(rest), " "), tc.want) || (tc.want == "" && strings.TrimSpace(line) != "") {
				t.Errorf("want %q with explanation %q:\n%s", tc.reason, tc.want, frame)
			}
			for _, unsafe := range []string{"sk-secret", "forged line", "\x1b]52;", "token_expired", "poo login", "HTTP 600"} {
				if strings.Contains(raw, unsafe) {
					t.Errorf("unsafe transcript contains %q", unsafe)
				}
			}
		})
	}
}

func TestAProviderLimitSaysWhenItResets(t *testing.T) {
	at := time.Date(2030, 1, 5, 6, 0, 0, 0, time.Local)
	got := settleReason("provider_limit", &protocol.ProviderDetail{Kind: "usage_limit", ResetsAt: at.UTC().Format(time.RFC3339)})
	if want := "provider_limit — quota exhausted; check your usage limits; resets Jan 5 06:00"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAResetLaterTodayOmitsTheDate(t *testing.T) {
	now := time.Date(2030, 1, 5, 1, 0, 0, 0, time.Local)
	if got := resetClock(now.Add(5*time.Hour), now); got != "06:00" {
		t.Errorf("got %q, want 06:00", got)
	}
}

func TestCancelStopsASessionThatWouldContinue(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 80, 24)
	feed(m, eventMsg{event: protocol.Event{Type: "run.settled", Payload: map[string]any{
		"run_id": "r1", "reason": "provider_limit",
		"detail": protocol.SettleDetail{Provider: &protocol.ProviderDetail{Kind: "usage_limit", ResumeAt: "2030-01-05T06:00:00Z"}},
	}}})
	if m.resumingRun != "r1" {
		t.Fatalf("waiting on %q, want the limited run", m.resumingRun)
	}
	if cmd := m.command("/cancel"); cmd == nil {
		t.Fatal("/cancel sent nothing")
	}
	if frame := ansi.Strip(m.render()); !strings.Contains(frame, "will not continue by itself") {
		t.Errorf("the transcript does not say the wait is off:\n%s", frame)
	}
}
