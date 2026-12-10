// Package gitstatus reads a directory's repository the way the footers
// render it: one "git status --porcelain=v2 --branch" read, parsed into
// the client's git facts.
//
// Every door reads the same package, so a repository renders the same
// facts — branch, distance from the upstream, the worktree's counts —
// whichever door draws its footer, and a change to the reading is made
// once.
package gitstatus

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/sdougbrown/poo/client"
)

// Runner runs git with argv in dir and returns its standard output.
//
// The view host backs it with the executor and the scrubbed environment
// a session's tools get, so its read runs where and as the session's own
// commands do; the repl runs the plain binary. The context bounds the
// run: a runner stops the command when it ends.
type Runner func(ctx context.Context, dir string, argv []string) ([]byte, error)

// Argv is the one read the reader makes: the branch and the worktree in
// porcelain v2, the format git keeps stable for tools.
//
// The command is hardened against the repository it reads. A footer now
// reads a directory the session chose rather than the one it was opened
// in, and a repository can configure a program git runs for it: a
// core.fsmonitor hook, an untracked-file cache, a pager, a hooks path. The
// config the read carries turns those off.
//
// This is not a sandbox. An executable content filter (.gitattributes with a
// filter driver, or a clean/smudge command) still runs if the repository's
// own config names one, and `status` does not exercise every filter. The read
// is safe against a repository that configures a program, not against a
// repository that ships one the config already names. A caller that must read
// an untrusted repository confines the read to metadata, or runs it under an
// executor that denies the programs.
// --no-optional-locks is git's own flag, so it goes before the subcommand:
// it keeps the read from taking the index lock a concurrent tool needs.
var Argv = []string{
	"git",
	"--no-optional-locks",
	"-c", "core.fsmonitor=",
	"-c", "core.untrackedCache=false",
	"-c", "core.pager=cat",
	"-c", "core.hooksPath=" + os.DevNull,
	"status",
	"--porcelain=v2",
	"--branch",
}

// Read reads a directory's repository, nil when there is none to report:
// no runner, no directory, a directory outside a repository, or a read
// that failed or ran out of time. A detached head, which has no branch
// name to read, names itself by its commit.
func Read(ctx context.Context, run Runner, dir string) *client.Git {
	if run == nil || dir == "" {
		return nil
	}
	out, err := run(ctx, dir, Argv)
	if err != nil {
		return nil
	}
	git := Parse(out)
	if git.Branch == "" {
		if ref, err := run(ctx, dir, []string{"git", "rev-parse", "--short", "HEAD"}); err == nil {
			git.Branch = strings.TrimSpace(string(ref))
		}
	}
	return &git
}

// Parse reads "git status --porcelain=v2 --branch" output.
//
// The branch headers give the branch and its distance from the upstream;
// each entry line counts once per side it changed. An ordinary or renamed
// entry's XY field says what is staged (X) and what is not (Y), "."
// meaning unchanged; an unmerged entry is work the person has not
// finished, so it counts as unstaged. A detached head names no branch.
func Parse(out []byte) client.Git {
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
			switch fields[1] {
			case "branch.head":
				// A branch name may hold spaces, so the name is
				// everything after the header — a Fields split would
				// keep only its first word.
				name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "# branch.head "))
				if name != "" && name != "(detached)" {
					git.Branch = name
				}
			case "branch.ab":
				if len(fields) > 3 {
					git.Ahead, _ = strconv.Atoi(strings.TrimPrefix(fields[2], "+"))
					git.Behind, _ = strconv.Atoi(strings.TrimPrefix(fields[3], "-"))
				}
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
