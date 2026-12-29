package tui

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/internal/sanitize"
)

// attachmentsDir is where a pasted file lands, under the session's working
// directory: inside it, so a session whose read is restricted to the working
// directory still reads the file.
const attachmentsDir = "attachments"

// attachmentMsg says where a pasted file landed, as the path the model reads
// it at, or why it did not land. id names the chip the draft holds for it.
type attachmentMsg struct {
	id int
	// path is where the file landed, as the model reads it at.
	path string
	// text is the paste to restore as plain text when the reference named
	// no file here — the chip the paste held dissolves back into it.
	text string
	err  error
}

// fileCandidate reads a paste as a candidate file path: an absolute path or
// a file URI, optionally quoted, with the space or line break a drag adds
// around it. Nothing here touches the filesystem — the probe is the
// command's, so a stat on a stalled mount cannot hold the loop.
func fileCandidate(text string) (string, bool) {
	ref := strings.TrimSpace(text)
	if len(ref) >= 2 && (ref[0] == '\'' || ref[0] == '"') && ref[len(ref)-1] == ref[0] {
		ref = ref[1 : len(ref)-1]
	}
	if u, err := url.Parse(ref); err == nil && strings.EqualFold(u.Scheme, "file") {
		// A URI naming another host names a file that is not here.
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", false
		}
		ref = fileURIPath(u.Path)
	}
	if !filepath.IsAbs(ref) || strings.ContainsFunc(ref, unicode.IsControl) {
		return "", false
	}
	return ref, true
}

// fileURIPath turns a file URI's path into a filesystem path. RFC 8089
// spells a Windows drive path as /C:/..., which is not a filesystem path
// there until the leading slash is dropped.
func fileURIPath(path string) string {
	if runtime.GOOS == "windows" {
		if len(path) >= 3 && path[0] == '/' && path[2] == ':' &&
			((path[1] >= 'a' && path[1] <= 'z') || (path[1] >= 'A' && path[1] <= 'Z')) {
			path = path[1:]
		}
		return filepath.FromSlash(path)
	}
	return path
}

// confirmFile names the regular file a candidate path reads as: the path
// itself, or the unescaped reading of it when the escaped one names nothing.
// The paste was not a file here when neither does.
func confirmFile(candidate string) (string, bool) {
	paths := []string{candidate}
	if strings.Contains(candidate, "\\") {
		paths = append(paths, unescape(candidate))
	}
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return filepath.Clean(path), true
		}
	}
	return "", false
}

// unescape removes the backslashes a terminal puts before a dropped path's
// spaces and other shell characters.
func unescape(path string) string {
	if runtime.GOOS == "windows" {
		// A Windows path keeps its separator backslashes; only the
		// backslash a terminal puts before an escaped space is removed.
		return strings.ReplaceAll(path, `\ `, " ")
	}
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
	dir, err := ensureAttachments(workingDir)
	if err != nil {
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

func ensureAttachments(workingDir string) (string, error) {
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
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not an attachment directory: %s", dir)
	}
	return dir, nil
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

// attachedLabel is what the transcript and the model read for a
// landed file: that the person pasted it, and where it now is.
func attachedLabel(path string) string {
	return fmt.Sprintf("[Pasted file: %s]", path)
}

// attach takes a paste that names a file: the draft holds a chip for it while
// the file lands, and the landing comes back as an attachmentMsg.
func (m *model) attach(candidate, pasted string) tea.Cmd {
	id, cmd := m.editor.attach(filepath.Base(candidate), strings.TrimSpace(pasted))
	dir := m.state.Session.WorkingDir
	return tea.Batch(cmd, func() tea.Msg {
		// The probe runs here, off the update thread: a stat on a stalled
		// mount must not hold the loop. A candidate that is no file here
		// settles the chip back into the text the paste carried.
		source, ok := confirmFile(candidate)
		if !ok {
			return attachmentMsg{id: id, text: pasted}
		}
		path, err := land(dir, source)
		return attachmentMsg{id: id, path: path, err: err}
	})
}

// attached puts a landed file's path in the draft where its chip stands. A
// file that did not land leaves the text as pasted, and the transcript says
// why.
func (m *model) attached(msg attachmentMsg) {
	switch {
	case msg.text != "":
		// The candidate named no file here: the paste was text all
		// along, and the chip dissolves back into it.
		m.editor.settle(msg.id, "", msg.text)
	case msg.err != nil:
		m.editor.settle(msg.id, "", "")
		m.fail(fmt.Sprintf("the pasted file was not attached, so the draft keeps its path as text: %v", msg.err))
	default:
		m.editor.settle(msg.id, "["+sanitize.Line(filepath.Base(msg.path))+"]", attachedLabel(msg.path))
	}
}
