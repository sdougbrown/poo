package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/sdougbrown/poo/internal/term"
	"github.com/sdougbrown/poo/provider/auth"
)

// replace reports whether a credential the file already holds may be replaced.
//
// The store's rule is that nothing replaces a credential without an explicit action: --force is
// one, and answering the prompt is the other. A run with no terminal to ask on has neither, so it
// refuses. The question the rule asks is whether an entry is there, not whether it decodes — an
// entry poo cannot read is still an entry.
//
// The caller reports a failure with its own name, so one rule serves every command that writes a
// credential.
func replace(credentials auth.Credentials, provider auth.Provider, force bool, command string, in *bufio.Scanner, stderr io.Writer) (bool, bool) {
	held, err := credentials.Holds(provider.ID)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", command, err)
		return false, true
	}
	if !held {
		return false, false
	}
	if force {
		return true, false
	}
	signedIn := ""
	if status, err := credentials.Status(provider); err == nil && status.AccountID != "" {
		signedIn = " as " + status.AccountID
	}
	if !interactive() {
		fmt.Fprintf(stderr, "%s: %s already holds a credential for %s: pass --force to replace it\n",
			command, credentials.Path, provider.ID)
		return false, true
	}
	fmt.Fprintf(stderr, "%s already holds a credential for %s%s.\n", credentials.Path, provider.ID, signedIn)
	fmt.Fprint(stderr, "Replace it? [y/N] ")
	scanner := in
	if scanner == nil {
		scanner = bufio.NewScanner(os.Stdin)
	}
	if !confirmed(scanner) {
		fmt.Fprintf(stderr, "%s: the credential was left as it was\n", command)
		return false, true
	}
	return true, false
}

// interactive reports whether there is a terminal to ask on.
//
// The question is internal/term's, so this and the repl answer it the same way.
// The var is the tests' seam: their input is a pipe.
var interactive = func() bool {
	return term.IsTerminal(os.Stdin)
}

// browserLauncher is how a URL is opened in a browser on this platform: the words the command
// takes before the URL, and whether this session is expected to have a browser at all —
// darwin and windows always do, and elsewhere the display's environment says so. The one
// answer serves both the choice of sign-in and the launch, so the two cannot disagree.
var browserLauncher = func() (words []string, expected bool) {
	switch runtime.GOOS {
	case "darwin":
		return []string{"open"}, true
	case "windows":
		return []string{"rundll32", "url.dll,FileProtocolHandler"}, true
	default:
		return []string{"xdg-open"}, os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
	}
}

// browserAvailable reports whether this machine can open a browser.
//
// An SSH session never opens one, whatever a tty suggests: the browser would open on the
// far side of the wire. Past that, the answer is the launcher's: a desktop machine has
// one — darwin and windows always do, and elsewhere the display's environment says so.
// Redirected output says nothing about a browser, so it is not asked about.
var browserAvailable = func() bool {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" {
		return false
	}
	_, expected := browserLauncher()
	return expected
}

// confirmed reads one answer, and reads anything but yes as no.
func confirmed(in *bufio.Scanner) bool {
	if !in.Scan() {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(in.Text()))
	return answer == "y" || answer == "yes"
}
