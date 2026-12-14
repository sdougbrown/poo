package sessionhint

import "testing"

func TestResumeRendersTheCommandForAPerson(t *testing.T) {
	cases := []struct {
		name string
		door string
		id   string
		sess string
		dir  string
		args []string
		want string
	}{
		{
			name: "named session",
			door: "poo repl",
			id:   "s1",
			sess: "fix tests",
			dir:  "/repo",
			want: "session s1 (fix tests): resume with poo repl --resume s1 --working-dir /repo",
		},
		{
			name: "unnamed session in a path with spaces",
			door: "poo tui",
			id:   "s2",
			dir:  "/my repo",
			want: "session s2: resume with poo tui --resume s2 --working-dir '/my repo'",
		},
		{
			name: "no working directory",
			door: "poo repl",
			id:   "s3",
			want: "session s3: resume with poo repl --resume s3",
		},
		{
			name: "store selection flags carry into the resume command",
			door: "poo repl",
			id:   "s4",
			dir:  "/repo",
			args: []string{"serve", "--settings=/my config.yaml", "--session-dir", "/store/dir", "--model=other"},
			want: "session s4: resume with poo repl --resume s4 --settings '/my config.yaml' --session-dir /store/dir --working-dir /repo",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Resume(tc.door, tc.id, tc.sess, tc.dir, tc.args); got != tc.want {
				t.Errorf("Resume() = %q, want %q", got, tc.want)
			}
		})
	}
}
