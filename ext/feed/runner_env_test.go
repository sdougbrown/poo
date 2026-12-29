package feed_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/ext/feed"
	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
)

func TestRunnerWithEnvDeliversStdin(t *testing.T) {
	input := "hello from stdin\n"
	argv := []string{pooexec.BashPath(), "-c", `printf '{"text":"%s"}\n' "$(cat)"`}
	run := feed.RunnerWithEnv(argv, []string{"PATH=/usr/bin:/bin"}, &input, bash.NewLocal())
	var got []string
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := run(ctx, t.TempDir(), nil, func(_, text string, _ *feed.Image, _ json.RawMessage) error {
		got = append(got, text)
		return nil
	}, silent())
	if err != nil {
		t.Fatalf("RunnerWithEnv failed: %v", err)
	}
	if len(got) != 1 || got[0] != "hello from stdin" {
		t.Errorf("emitted %v, want the stdin text", got)
	}
}

func TestRunnerWithEnvClassifiesFailuresWithSentinels(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want error
	}{
		{
			name: "command failed",
			argv: []string{pooexec.BashPath(), "-c", "exit 7"},
			want: feed.ErrCommandFailed,
		},
		{
			name: "malformed output",
			argv: []string{pooexec.BashPath(), "-c", `printf 'not-json\n'`},
			want: feed.ErrMalformedOutput,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := feed.RunnerWithEnv(c.argv, []string{"PATH=/usr/bin:/bin"}, nil, bash.NewLocal())
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := run(ctx, t.TempDir(), nil, func(_, _ string, _ *feed.Image, _ json.RawMessage) error { return nil }, silent())
			if err == nil {
				t.Fatal("the attempt succeeded, want a failure")
			}
			if !errors.Is(err, c.want) {
				t.Errorf("error = %v, want %v", err, c.want)
			}
		})
	}
	if got := feed.ErrCommandFailed.Error(); !strings.Contains(got, "exited") {
		t.Errorf("sentinel text = %q", got)
	}
}
