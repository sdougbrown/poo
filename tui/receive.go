package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/trzsz/trzsz-go/trzsz"
)

const receiverArg = "--internal-trzsz-receiver"

// RunReceiver dispatches the private subprocess before normal CLI parsing.
func RunReceiver() (int, bool) {
	if len(os.Args) < 2 || os.Args[1] != receiverArg {
		return 0, false
	}
	os.Args = append([]string{"trz"}, os.Args[2:]...)
	return trzsz.TrzMain(), true
}

type receiveResult struct {
	files []attachmentMsg
	err   error
}

type receiver struct {
	ctx             context.Context
	executable, dir string
	directory       bool
	in              io.Reader
	out, stderr     io.Writer
	result          receiveResult
}

func (r *receiver) SetStdin(in io.Reader)   { r.in = in }
func (r *receiver) SetStdout(out io.Writer) { r.out = out }
func (r *receiver) SetStderr(out io.Writer) { r.stderr = out }

func (r *receiver) Run() error {
	if r.dir == "" {
		return errors.New("the session's working directory is not known yet")
	}
	dir, err := ensureAttachments(r.dir)
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp(dir, ".upload-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	// trzsz starts a fresh timeout per protocol read, including tunnel traffic.
	// The chooser precedes those reads and has no transfer deadline.
	args := []string{receiverArg, "-t", "600"}
	if r.directory {
		args = append(args, "-d")
	}
	args = append(args, "--", stage)
	cmd := exec.CommandContext(r.ctx, r.executable, args...)
	cmd.Stdin, cmd.Stderr = r.in, r.stderr
	receipt := &receiveReceipt{stage: stage}
	cmd.Stdout = io.MultiWriter(r.out, receipt)
	if err := cmd.Run(); err != nil {
		return err
	}
	if receipt.cancelled {
		return nil
	}
	if !receipt.saved {
		return errors.New("the transfer did not complete")
	}
	entries, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	// Publish the batch in one rename, only after the upstream receiver has
	// verified checksums and read the client's EXIT frame.
	name := strings.TrimPrefix(filepath.Base(stage), ".")
	if err := os.Rename(stage, filepath.Join(dir, name)); err != nil {
		return err
	}
	for _, entry := range entries {
		r.result.files = append(r.result.files, attachmentMsg{path: filepath.Join(attachmentsDir, name, entry.Name())})
	}
	return nil
}

// The private staging path is not sent in the protocol. TrzMain can return
// zero on cancellation or failure, but only its successful completion text
// names that path. The terminal reset and receipt are always on stdout,
// even when protocol output goes through a tunnel or the tmux client tty.
type receiveReceipt struct {
	stage            string
	tail             []byte
	saved, cancelled bool
}

func (r *receiveReceipt) Write(p []byte) (int, error) {
	const reset = "\x1b[u\x1b[0J"
	data := append(r.tail, p...)
	for _, line := range bytes.Split(data, []byte("\r\n")) {
		if _, msg, ok := bytes.Cut(line, []byte(reset)); ok {
			// Upstream prints "Interrupted" when the transfer is
			// cancelled — the spelling its own sender writes.
			if bytes.Equal(msg, []byte("Interrupted")) {
				r.cancelled = true
			}
			if bytes.HasPrefix(msg, []byte("Saved ")) && bytes.HasSuffix(msg, []byte(" to "+r.stage)) {
				r.saved = true
			}
		}
	}
	r.tail = append(r.tail[:0], data[max(0, len(data)-2*len(r.stage)-512):]...)
	return len(p), nil
}

func (m *model) receive(directory bool) tea.Cmd {
	if !m.term.ssh || !m.term.interactive {
		m.fail("file transfer needs an interactive tssh connection")
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		m.fail(fmt.Sprintf("start file receiver: %v", err))
		return nil
	}
	r := &receiver{ctx: m.ctx, executable: executable, dir: m.state.Session.WorkingDir, directory: directory}
	return tea.Exec(r, func(err error) tea.Msg {
		r.result.err = err
		return r.result
	})
}
