package bash_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/tool/bash"
)

func TestBackgroundShorthand(t *testing.T) {
	for _, tt := range []struct {
		command    string
		background string
		want       string
		refuse     bool
		// advice is the guidance the refusal must carry: "job", the
		// "background": true escape, or "detach", the detached
		// spelling that survives the teardown. Empty means the
		// refusal's text is not pinned.
		advice string
	}{
		{command: `listen&`, want: `listen`},
		{command: `listen &# ready`, want: `listen # ready`},
		{command: `prepare && listen >out 2>&1 & # ready`, want: `prepare && listen >out 2>&1 # ready`},
		{command: `printf '%s' café\ &`, want: `printf '%s' café\ `},
		{command: `printf '%s' '&'`},
		{command: `printf '%s' \&`},
		{command: `listen & wait "$!"`},
		// time does not change what the list runs, so it is the same
		// job.
		{command: `time make build &`, want: `time make build`},
		{command: `time -p make build &`, want: `time -p make build`},
		// A compound body behind a trailing & is refused: the model
		// cannot hand this shape a body it cannot check.
		{command: `{ listen; } &`, refuse: true, advice: "job"},
		{command: `(listen) &`, refuse: true, advice: "job"},
		{command: `for i in 1 2; do listen; done &`, refuse: true, advice: "job"},
		{command: `prepare; listen &`, refuse: true, advice: "job"},
		{command: `listen & other &`, refuse: true, advice: "job"},
		{command: `listen "$(other)" &`, refuse: true, advice: "job"},
		// Negation does not survive the rewrite: bash ignores it on a
		// backgrounded list, and the foreground command would carry it.
		{command: `! listen &`, refuse: true, advice: "job"},
		// coproc cannot be a job, and the rewrite would turn it back
		// into a foreground coproc that blocks on its own child.
		{command: `coproc listen &`, refuse: true, advice: "job"},
		// A detached command is the one spelling that outlives a
		// foreground call, so its refusal points at detachment, not at
		// the job, whose teardown would kill it.
		{command: `setsid listen &`, refuse: true, advice: "detach"},
		// nohup only ignores SIGHUP and disown only edits the shell's
		// job table: the teardown still reaches them, so they are the
		// job's to refuse.
		{command: `nohup listen &`, refuse: true, advice: "job"},
		{command: `disown listen &`, refuse: true, advice: "job"},
		{command: "cat <<'END' &\ncontent\nEND", refuse: true, advice: "job"},
		// The reserved argument stays out of the shorthand: the
		// shorthand translates the call, and the core decides the
		// argument itself.		{command: `listen &`, background: "false", want: `listen`},
	} {
		t.Run(tt.command+" background="+tt.background, func(t *testing.T) {
			command, err := json.Marshal(tt.command)
			if err != nil {
				t.Fatal(err)
			}
			args := map[string]json.RawMessage{"command": command}
			if tt.background != "" {
				args["background"] = json.RawMessage(tt.background)
			}
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			got, err := bash.New().BackgroundShorthand(raw)
			if tt.refuse {
				if err == nil || got != nil {
					t.Fatalf("got %s, %v; want a refusal", got, err)
				}
				checkAdvice(t, tt.advice, err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				if got != nil {
					t.Fatalf("got %s; want no rewrite", got)
				}
				return
			}
			var effective struct {
				Command    string          `json:"command"`
				Background json.RawMessage `json:"background"`
			}
			if err := json.Unmarshal(got, &effective); err != nil {
				t.Fatal(err)
			}
			if effective.Command != tt.want {
				t.Fatalf("got %s; want command %q", got, tt.want)
			}
			if tt.background != "" && string(effective.Background) != tt.background {
				t.Fatalf("got %s; want the reserved argument passed through untouched", got)
			}
		})
	}
}

// checkAdvice holds a refusal to the guidance it must carry.
//
// A refusal that names the wrong escape hatch is worse than one that
// names none: the model follows it, and the advice fails.
func checkAdvice(t *testing.T, advice string, err error) {
	t.Helper()
	text := err.Error()
	switch advice {
	case "job":
		if !strings.Contains(text, `"background": true`) {
			t.Errorf("the refusal does not point at a background job: %s", text)
		}
	case "detach":
		if !strings.Contains(text, "setsid") {
			t.Errorf("the refusal does not point at detaching the command: %s", text)
		}
		if strings.Contains(text, `"background": true`) {
			t.Errorf("the refusal points at a job that would kill the detached command: %s", text)
		}
	}
}
