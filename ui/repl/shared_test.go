package repl

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestSharedExit(t *testing.T) {
	for _, tt := range []struct {
		input                     string
		attached, supported, busy bool
		want, notice              string
		code                      int
	}{
		{"/detach\n/quit\n", false, false, false, "close", "not attached", 0},
		{"/detach\n", true, true, false, "detach", "poo --attach --resume", 0},
		{"/kill\n", true, true, true, "close", "attached", 0},
		{"/q\n", true, true, false, "conditional", "attached", 0},
		{"", true, true, false, "conditional", "attached", 0},
		{"/exit\nd\n", true, true, true, "conditional detach", "attachments=2", 0},
		{"/quit\nk\n", true, true, true, "conditional close", "jobs=3", 0},
		{"/quit\n\n/quit\ncancel\n/detach\n", true, true, true, "conditional conditional detach", "feeds=4", 0},
		{"/quit\n", true, true, true, "conditional", "running=true", 0},
		{"", true, false, false, "", "server does not support shared attachments", 1},
	} {
		t.Run(tt.input, func(t *testing.T) {
			s := &fakeServer{t: t, shared: tt.supported, busy: tt.busy}
			in, out := pipeUp(t, s)
			var buf bytes.Buffer
			code := Run(Options{WorkingDir: t.TempDir(), Attached: tt.attached, In: strings.NewReader(tt.input), Out: &buf, StartServer: func([]string) (io.WriteCloser, io.ReadCloser, func() error, error) { return in, out, nil, nil }})
			s.mu.Lock()
			defer s.mu.Unlock()
			if code != tt.code || strings.Join(s.exits, " ") != tt.want || !strings.Contains(buf.String(), tt.notice) {
				t.Fatalf("exit %d; requests %v; transcript %s", code, s.exits, buf.String())
			}
		})
	}
}

func TestSharedExitAlreadyEnded(t *testing.T) {
	s := &fakeServer{t: t, shared: true, gone: true}
	in, out := pipeUp(t, s)
	var buf bytes.Buffer
	code := Run(Options{WorkingDir: t.TempDir(), Attached: true, In: strings.NewReader("/quit\n"), Out: &buf, StartServer: func([]string) (io.WriteCloser, io.ReadCloser, func() error, error) { return in, out, nil, nil }})
	if code != 0 || strings.Contains(buf.String(), "session not found") {
		t.Fatalf("exit %d; transcript %s", code, buf.String())
	}
}
