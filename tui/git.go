package tui

import (
	"os/exec"
	"strconv"
	"strings"

	"github.com/sdougbrown/poo/client"
)

// readGit reads the repository state of a directory.
//
// The client assembles the same state a host would: the snapshot says what the
// session is doing, and the repository is a fact only the machine holding the
// working directory knows. One command answers all of it — the branch, the
// distance from its upstream and the worktree's counts — so a repository with
// many changes is read once instead of four times.
//
// A directory that is not a repository, or a machine with no git, has no git
// state at all: the client reports that as nil rather than as a clean tree.
func readGit(dir string) (client.Git, bool) {
	if dir == "" {
		return client.Git{}, false
	}
	out, err := exec.Command("git", "-C", dir, "status", "--porcelain=v2", "--branch", "--untracked-files=normal").Output()
	if err != nil {
		return client.Git{}, false
	}
	return parseGitStatus(string(out)), true
}

// parseGitStatus reads the porcelain v2 status git prints for a worktree.
func parseGitStatus(status string) client.Git {
	git := client.Git{}
	for _, line := range strings.Split(status, "\n") {
		switch {
		case strings.HasPrefix(line, "# branch.head "):
			if branch := strings.TrimPrefix(line, "# branch.head "); branch != "(detached)" {
				git.Branch = branch
			}
		case strings.HasPrefix(line, "# branch.ab "):
			fields := strings.Fields(strings.TrimPrefix(line, "# branch.ab "))
			if len(fields) == 2 {
				git.Ahead = magnitude(fields[0], "+")
				git.Behind = magnitude(fields[1], "-")
			}
		case strings.HasPrefix(line, "? "):
			git.Untracked++
		case strings.HasPrefix(line, "1 "), strings.HasPrefix(line, "2 "), strings.HasPrefix(line, "u "):
			fields := strings.Fields(line)
			if len(fields) < 2 || len(fields[1]) != 2 {
				continue
			}
			if fields[1][0] != '.' {
				git.Staged++
			}
			if fields[1][1] != '.' {
				git.Unstaged++
			}
		}
	}
	return git
}

// magnitude reads a porcelain count such as "+3" and reports its value. A
// count git did not print is no distance, not a failure: the footer shows no
// arrow either way.
func magnitude(field, sign string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(field, sign))
	if err != nil {
		return 0
	}
	return n
}
