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
// The command is hardened against the repository it reads. A repository can
// configure a program git runs for it: a core.fsmonitor hook, an
// untracked-file cache, a pager, a hooks path. The config the read carries
// turns those off.
//
// It is still not safe on a repository the session did not choose. `status`
// runs an executable content filter that the repository's own .gitattributes
// and .git/config name — a clean or smudge command — and no flag turns that
// off. A caller that reads a root the session chose uses ReadMetadata
// instead, which runs no filter.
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
//
// It runs `status`, which can execute a content filter the repository names.
// Use it only for a directory the session was opened in; ReadMetadata is the
// read for a root the session chose.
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

// MetadataArgv reads the branch and its distance from the upstream without
// touching the worktree. None of these runs a content filter.
var MetadataArgv = [][]string{
	{"git", "rev-parse", "--abbrev-ref", "HEAD"},
	{"git", "rev-list", "--count", "--left-right", "@{u}...HEAD"},
}

// ReadMetadata reads a repository's branch and its distance from the
// upstream, and nothing about the worktree.
//
// It is the read for a root the session chose rather than the one it was
// opened in. `git status` runs an executable content filter the repository
// names, so a status read of an untrusted root runs that repository's code;
// rev-parse and rev-list do not. The counts the worktree would give up —
// staged, unstaged, untracked — are not available this way, and a row drawn
// from this read has none.
//
// A detached head names itself by its commit, as Read does.
func ReadMetadata(ctx context.Context, run Runner, dir string) *client.Git {
	if run == nil || dir == "" {
		return nil
	}
	out, err := run(ctx, dir, MetadataArgv[0])
	if err != nil {
		return nil
	}
	name := strings.TrimSpace(string(out))
	git := client.Git{}
	if name != "" && name != "HEAD" {
		git.Branch = name
	} else if ref, err := run(ctx, dir, []string{"git", "rev-parse", "--short", "HEAD"}); err == nil {
		git.Branch = strings.TrimSpace(string(ref))
	}
	if ahead, err := run(ctx, dir, MetadataArgv[1]); err == nil {
		fields := strings.Fields(string(ahead))
		if len(fields) == 2 {
			git.Ahead, _ = strconv.Atoi(fields[1])
			git.Behind, _ = strconv.Atoi(fields[0])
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
