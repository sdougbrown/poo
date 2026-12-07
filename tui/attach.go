package tui

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/internal/fileio"
)

// attachmentsDir is where a pasted file lands, under the session's working
// directory: inside it, so a session whose read is restricted to the working
// directory still reads the file.
const attachmentsDir = "attachments"

// attachmentMsg says where a pasted file landed, as the path the model reads
// it at, or why it did not land. id names the chip the draft holds for it.
type attachmentMsg struct {
	id   int
	path string
	err  error
}

// fileReference reads a paste as a reference to one regular file on this
// machine: an absolute path or a file URI, optionally quoted, with the space
// or line break a drag adds around it. A path a terminal escaped with
// backslashes is read unescaped when the escaped one names no file. Anything
// else — text, a directory, a path that names nothing here — is not a
// reference, and pastes as text.
func fileReference(text string) (string, bool) {
	ref := strings.TrimSpace(text)
	if len(ref) >= 2 && (ref[0] == '\'' || ref[0] == '"') && ref[len(ref)-1] == ref[0] {
		ref = ref[1 : len(ref)-1]
	}
	if u, err := url.Parse(ref); err == nil && strings.EqualFold(u.Scheme, "file") {
		// A URI naming another host names a file that is not here.
		if u.Host != "" && u.Host != "localhost" {
			return "", false
		}
		ref = u.Path
	}
	if !filepath.IsAbs(ref) || strings.ContainsFunc(ref, unicode.IsControl) {
		return "", false
	}
	candidates := []string{ref}
	if strings.Contains(ref, "\\") {
		candidates = append(candidates, unescape(ref))
	}
	for _, path := range candidates {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return filepath.Clean(path), true
		}
	}
	return "", false
}

// unescape removes the backslashes a terminal puts before a dropped path's
// spaces and other shell characters.
func unescape(path string) string {
	var b strings.Builder
	escaped := false
	for _, r := range path {
		if r == '\\' && !escaped {
			escaped = true
			continue
		}
		escaped = false
		b.WriteRune(r)
	}
	return b.String()
}

// land puts the file at source where the session's tools read it, and returns
// that path relative to workingDir. A file already under the working
// directory stays where it is. Any other is copied into attachmentsDir under
// its own name, or the name with a number added when an earlier attachment
// holds it.
func land(workingDir, source string) (string, error) {
	if workingDir == "" {
		return "", errors.New("the session's working directory is not known yet")
	}
	if rel, err := filepath.Rel(workingDir, source); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return rel, nil
	}
	dir := filepath.Join(workingDir, attachmentsDir)
	if err := os.Mkdir(dir, fileio.DirMode); err == nil {
		// A directory the interface made ignores itself, so the copies never
		// show in the repository's status or reach a commit.
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*\n"), fileio.FileMode); err != nil {
			return "", err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := createUnique(dir, filepath.Base(source))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(out.Name())
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(out.Name())
		return "", err
	}
	return filepath.Join(attachmentsDir, filepath.Base(out.Name())), nil
}

// createUnique creates a new file in dir named name, or name with -1, -2 and
// so on before its extension when the name is taken.
func createUnique(dir, name string) (*os.File, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for n := 0; ; n++ {
		candidate := name
		if n > 0 {
			candidate = stem + "-" + strconv.Itoa(n) + ext
		}
		f, err := os.OpenFile(filepath.Join(dir, candidate), os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileio.FileMode)
		if !errors.Is(err, fs.ErrExist) {
			return f, err
		}
	}
}

// attachedLabel is what the draft, the transcript and the model read for a
// landed file: that the person pasted it, and where it now is.
func attachedLabel(path string) string {
	return fmt.Sprintf("[Pasted file: %s]", path)
}

// attach takes a paste that names a file: the draft holds a chip for it while
// the file lands, and the landing comes back as an attachmentMsg.
func (m *model) attach(source, pasted string) tea.Cmd {
	id, cmd := m.editor.attach(filepath.Base(source), strings.TrimSpace(pasted))
	dir := m.state.Session.WorkingDir
	return tea.Batch(cmd, func() tea.Msg {
		path, err := land(dir, source)
		return attachmentMsg{id: id, path: path, err: err}
	})
}

// attached puts a landed file's path in the draft where its chip stands. A
// file that did not land leaves the text as pasted, and the transcript says
// why.
func (m *model) attached(msg attachmentMsg) {
	if msg.err != nil {
		m.editor.settle(msg.id, "")
		m.fail(fmt.Sprintf("the pasted file was not attached, so the draft keeps its path as text: %v", msg.err))
		return
	}
	m.editor.settle(msg.id, attachedLabel(msg.path))
}
