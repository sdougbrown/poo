package tui

import (
	"bytes"
	"io"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestSharedExit(t *testing.T) {
	for _, tt := range []struct{ command, choice, want string }{
		{"standalone", "", "close"},
		{"disconnect", "", ""},
		{"interrupt", "", "conditional"},
		{"interrupt", "ctrl+c", "conditional detach"},
		{"/detach", "", "detach"},
		{"/kill", "", "close"},
		{"/quit", "", "conditional"},
		{"ctrl+d", "", "conditional"},
		{"/exit", "d", "conditional detach"},
		{"/q", "k", "conditional close"},
		{"/quit", "c", "conditional detach"},
	} {
		t.Run(tt.command+tt.choice, func(t *testing.T) {
			s := &fakeServer{t: t, shared: tt.command != "standalone", busy: tt.choice != ""}
			m, sess := openTestModel(t, s, func(o *Options) { o.Attached = s.shared })
			size(t, m, 120, 30)
			var cmd tea.Cmd
			switch tt.command {
			case "standalone":
				cmd = m.command("/quit")
			case "disconnect":
				cmd = feed(m, closedMsg{})
			case "interrupt":
				cmd = m.key(tea.KeyPressMsg{Code: 3})
			case "ctrl+d":
				cmd = m.key(tea.KeyPressMsg{Code: 4})
			default:
				cmd = m.command(tt.command)
			}
			if tt.choice != "" {
				if cmd == nil || feed(m, cmd()) != nil {
					t.Fatal("quit did not wait for confirmation")
				}
				footer := strings.Join(m.footerLines(), " ")
				for _, word := range []string{"attachments=2", "running=true", "jobs=3", "feeds=4", "detach", "kill", "cancel"} {
					if !strings.Contains(footer, word) {
						t.Fatalf("missing %s: %s", word, footer)
					}
				}
				if tt.choice == "ctrl+c" {
					cmd = feed(m, tea.KeyPressMsg{Code: 3})
				} else {
					cmd = feed(m, tea.KeyPressMsg{Code: rune(tt.choice[0]), Text: tt.choice})
				}
				if tt.choice == "c" {
					if cmd != nil {
						t.Fatal("cancel quit")
					}
					cmd = m.command("/detach")
				}
			}
			if cmd == nil {
				t.Fatal("no exit")
			}
			if msg := cmd(); msg != nil {
				if _, ok := msg.(tea.QuitMsg); !ok {
					cmd = feed(m, msg)
					if cmd == nil {
						t.Fatal("not quitting")
					}
					if _, ok := cmd().(tea.QuitMsg); !ok {
						t.Fatal("not quitting")
					}
				}
			}
			sess.close()
			if tt.command == "disconnect" && !m.detached {
				t.Fatal("disconnect did not set m.detached for reconnect hint")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if strings.Join(s.exits, " ") != tt.want {
				t.Fatalf("requests %v, want %s", s.exits, tt.want)
			}
		})
	}
}

func TestSharedCtrlDIgnoredWithNonEmptyDraft(t *testing.T) {
	s := &fakeServer{t: t, shared: true}
	m, sess := openTestModel(t, s, func(o *Options) { o.Attached = true })
	defer sess.close()
	size(t, m, 120, 30)
	m.editor.paste("draft text")
	if cmd := m.key(tea.KeyPressMsg{Code: 4}); cmd != nil {
		t.Fatalf("ctrl+d with non-empty draft triggered exit cmd")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.exits) != 0 {
		t.Fatalf("unexpected exits: %v", s.exits)
	}
}

func TestSharedExitErrors(t *testing.T) {
	for _, cmdName := range []string{"/quit", "/detach"} {
		t.Run("already_ended_"+cmdName, func(t *testing.T) {
			s := &fakeServer{t: t, shared: true, gone: true}
			m, sess := openTestModel(t, s, func(o *Options) { o.Attached = true })
			defer sess.close()
			size(t, m, 120, 30)
			cmd := m.command(cmdName)
			if cmd == nil {
				t.Fatal("expected exit cmd")
			}
			next := feed(m, cmd())
			if next == nil {
				t.Fatal("expected tea.Quit for already-ended session")
			}
			if _, ok := next().(tea.QuitMsg); !ok {
				t.Fatal("expected QuitMsg for already-ended session")
			}
		})
	}
	t.Run("generic_error_surfaces_without_quitting", func(t *testing.T) {
		s := &fakeServer{t: t, shared: true, failClose: true}
		m, sess := openTestModel(t, s, func(o *Options) { o.Attached = true })
		defer sess.close()
		size(t, m, 120, 30)
		cmd := m.command("/quit")
		if cmd == nil {
			t.Fatal("expected exit cmd")
		}
		if next := feed(m, cmd()); next != nil {
			t.Fatalf("generic exit error should not quit, got cmd")
		}
		if !strings.Contains(screenText(m), "close refused") {
			t.Fatalf("expected failure in screen:\n%s", screenText(m))
		}
	})
}

func TestSharedUnsupportedCapability(t *testing.T) {
	s := &fakeServer{t: t, shared: true, noAttachCap: true}
	in, out := s.pipeUp()
	var buf bytes.Buffer
	code := Run(Options{
		WorkingDir: t.TempDir(),
		Attached:   true,
		In:         strings.NewReader(""),
		Out:        &buf,
		StartServer: func([]string) (io.WriteCloser, io.ReadCloser, func() error, error) {
			return in, out, func() error { return nil }, nil
		},
	})
	if code != 1 || !strings.Contains(buf.String(), "server does not support shared attachments") {
		t.Fatalf("exit %d; out %s", code, buf.String())
	}
}
