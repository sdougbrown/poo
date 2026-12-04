package viewhost

import (
	"bufio"
	"bytes"
	"context"
	"strconv"
	"strings"

	"github.com/sdougbrown/poo/client"
)

// GitRunner runs git with argv in dir and returns its standard output.
//
// The binary backs it with the executor and the scrubbed environment a
// session's tools get, so the host's read of a repository runs where and as
// the session's own commands do. The context bounds the run: a runner stops
// the command when it ends.
type GitRunner func(ctx context.Context, dir string, argv []string) ([]byte, error)

// gitStatusArgv is the one read the provider makes: the branch and the
// worktree in porcelain v2, the format git keeps stable for tools.
var gitStatusArgv = []string{"git", "status", "--porcelain=v2", "--branch"}

// readGit reads a directory's repository, nil when there is none to report:
// no runner, no directory, a directory outside a repository, or a read that
// failed or ran out of time.
func readGit(ctx context.Context, run GitRunner, dir string) *client.Git {
	if run == nil || dir == "" {
		return nil
	}
	out, err := run(ctx, dir, gitStatusArgv)
	if err != nil {
		return nil
	}
	git := parsePorcelain(out)
	return &git
}

// parsePorcelain reads "git status --porcelain=v2 --branch" output.
//
// The branch headers give the branch and its distance from the upstream; each
// entry line counts once per side it changed. An ordinary or renamed entry's
// XY field says what is staged (X) and what is not (Y), "." meaning
// unchanged; an unmerged entry is work the person has not finished, so it
// counts as unstaged.
func parsePorcelain(out []byte) client.Git {
	var git client.Git
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "#":
			switch {
			case fields[1] == "branch.head" && len(fields) > 2 && fields[2] != "(detached)":
				git.Branch = fields[2]
			case fields[1] == "branch.ab" && len(fields) > 3:
				git.Ahead, _ = strconv.Atoi(strings.TrimPrefix(fields[2], "+"))
				git.Behind, _ = strconv.Atoi(strings.TrimPrefix(fields[3], "-"))
			}
		case "1", "2":
			xy := fields[1]
			if len(xy) != 2 {
				continue
			}
			if xy[0] != '.' {
				git.Staged++
			}
			if xy[1] != '.' {
				git.Unstaged++
			}
		case "u":
			git.Unstaged++
		case "?":
			git.Untracked++
		}
	}
	return git
}
