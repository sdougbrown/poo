package tui

import (
	"github.com/charmbracelet/x/ansi"

	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/wire/protocol"
)

// openAttachModel opens a hostless model whose session works in dir.
func openAttachModel(t *testing.T, dir string) (*model, *fakeServer) {
	t.Helper()
	server := &fakeServer{t: t, state: protocol.LiveState{Session: protocol.LiveSession{WorkingDir: dir}}}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 120, 24)
	return m, server
}

// landing runs what a paste asked for and returns the landing among the
// messages it yields. The rest — the editor's cursor blink — is dropped.
func landing(t *testing.T, cmd tea.Cmd) attachmentMsg {
	t.Helper()
	msgs := make(chan tea.Msg, 8)
	var run func(tea.Cmd)
	run = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		go func() {
			msg := cmd()
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, cmd := range batch {
					run(cmd)
				}
				return
			}
			msgs <- msg
		}()
	}
	run(cmd)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case msg := <-msgs:
			if landed, ok := msg.(attachmentMsg); ok {
				return landed
			}
		case <-deadline:
			t.Fatal("the paste asked for no landing")
		}
	}
}

// fileURI renders a filesystem path as an RFC 8089 file URI.
func fileURI(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

// writeFile writes a file and returns its path.
func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestAPasteThatNamesAFileAttachesIt covers the detection: a paste that names
// one file on this machine shows an attaching chip the moment it lands in the
// draft, and any other paste lands as text.
func TestAPasteThatNamesAFileAttachesIt(t *testing.T) {
	src := t.TempDir()
	file := writeFile(t, filepath.Join(src, "my shot.png"), "png")
	folder := filepath.Join(src, "folder")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	uri := fileURI(file)
	escaped := strings.TrimPrefix(uri, "file://")
	for _, c := range []struct {
		name, paste string
		ssh         bool
		attaches    bool
	}{
		{"an absolute path", file, false, true},
		{"a file URI", "file://" + escaped, false, true},
		{"a localhost file URI", "file://localhost" + escaped, false, true},
		{"a quoted path with the drag's line break", "'" + file + "'\n", false, true},
		{"a double-quoted path with a CRLF", "\"" + file + "\"\r\n", false, true},
		{"a backslash-escaped path with a trailing space", strings.ReplaceAll(file, " ", "\\ ") + " ", false, true},
		{"plain text", "see the screenshot", false, false},
		{"a relative path", "my shot.png", false, false},
		{"a path that names nothing", filepath.Join(src, "gone.png"), false, false},
		{"a directory", folder, false, false},
		{"another host's file URI", "file://elsewhere" + escaped, false, false},
		{"two paths", file + "\n" + file, false, false},
		// Over ssh, a pasted path names a file on the machine the person
		// sits at: even a path that exists here stays text.
		{"a remote path over ssh", file, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, _ := openAttachModel(t, t.TempDir())
			m.term.ssh = c.ssh
			// The attach command is a batch: the paste's own message and
			// the landing's, each of which the loop would process.
			for _, sub := range expand(feed(m, tea.PasteMsg{Content: c.paste})) {
				if msg := sub(); msg != nil {
					m.Update(msg)
				}
			}
			frame := screenText(m)
			if strings.Contains(frame, "[Attaching") {
				t.Errorf("the paste %q left a chip attaching:\n%s", c.paste, frame)
			}
			landed := strings.Contains(frame, "[my shot.png]")
			if landed != c.attaches {
				t.Errorf("the paste %q attached=%v, want %v:\n%s", c.paste, landed, c.attaches, frame)
			}
			// A paste that stays text keeps its words, except a
			// multi-line one, which the draft holds as its placeholder.
			if !c.attaches && !strings.Contains(c.paste, "\n") && !strings.Contains(m.editor.text(), strings.TrimSpace(c.paste)) {
				t.Errorf("the paste %q did not stay as text:\n%s", c.paste, frame)
			}
		})
	}
}

// TestAttachmentsLandAndThePromptPointsAtThem covers two files pasted into one
// draft: each shows as a chip while it lands, enter waits for both, each chip
// takes the path its own file landed at — a second file of the same name
// lands beside the first — and the prompt the server receives names both
// paths as pasted files.
func TestAttachmentsLandAndThePromptPointsAtThem(t *testing.T) {
	work := t.TempDir()
	m, server := openAttachModel(t, work)
	first := writeFile(t, filepath.Join(t.TempDir(), "shot.png"), "first")
	second := writeFile(t, filepath.Join(t.TempDir(), "shot.png"), "second")

	typeText(t, m, "compare ")
	landFirst := feed(m, tea.PasteMsg{Content: fileURI(first) + "\n"})
	typeText(t, m, " with ")
	landSecond := feed(m, tea.PasteMsg{Content: second})
	if frame := screenText(m); !strings.Contains(frame, "compare [Attaching shot.png…] with [Attaching shot.png…]") {
		t.Fatalf("the draft does not show the pending chips:\n%s", frame)
	}
	press(t, m, "enter")
	if got := server.promptsSent(); len(got) != 0 {
		t.Fatalf("enter sent %q while the files were landing", got)
	}
	if frame := screenText(m); !strings.Contains(frame, "still being attached") {
		t.Fatalf("the transcript does not say why enter waited:\n%s", frame)
	}

	// The second paste lands first, and takes the name.
	feed(m, landing(t, landSecond))
	feed(m, landing(t, landFirst))
	want := "compare [Pasted file: " + filepath.Join(attachmentsDir, "shot-1.png") + "] with [Pasted file: " + filepath.Join(attachmentsDir, "shot.png") + "]"
	if frame := screenText(m); !strings.Contains(frame, "compare [shot-1.png] with [shot.png]") {
		t.Fatalf("the draft does not show where each file landed:\n%s", frame)
	}
	for name, content := range map[string]string{"shot.png": "second", "shot-1.png": "first"} {
		got, err := os.ReadFile(filepath.Join(work, attachmentsDir, name))
		if err != nil || string(got) != content {
			t.Errorf("attachments/%s holds %q (%v), want %q", name, got, err, content)
		}
	}

	typeText(t, m, "!")
	runCmd(t, m, press(t, m, "enter"))
	if got := server.promptsSent(); !slices.Equal(got, []string{want + "!"}) {
		t.Fatalf("the server got %q, want %q", got, want+"!")
	}
	if frame := screenText(m); !strings.Contains(frame, want+"!") {
		t.Errorf("the transcript does not show the line with the landed paths:\n%s", frame)
	}
}

func TestAFileInTheWorkingDirectoryIsNotCopied(t *testing.T) {
	work := t.TempDir()
	if err := os.Mkdir(filepath.Join(work, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	notes := writeFile(t, filepath.Join(work, "docs", "notes.txt"), "notes")
	m, _ := openAttachModel(t, work)
	feed(m, landing(t, feed(m, tea.PasteMsg{Content: notes})))
	if frame := screenText(m); !strings.Contains(frame, "[notes.txt]") {
		t.Fatalf("the draft does not point at the file where it is:\n%s", frame)
	}
	if _, err := os.Stat(filepath.Join(work, attachmentsDir)); !os.IsNotExist(err) {
		t.Errorf("a file the session already reads was copied: %v", err)
	}
}

// TestAFileThatCannotLandStaysText covers a landing that fails: the draft holds
// the path as pasted, as typed text, the transcript says why, and enter sends
// the path as written.
func TestAFileThatCannotLandStaysText(t *testing.T) {
	work := t.TempDir()
	writeFile(t, filepath.Join(work, attachmentsDir), "a file where the directory goes")
	m, server := openAttachModel(t, work)
	shot := writeFile(t, filepath.Join(t.TempDir(), "shot.png"), "png")

	typeText(t, m, "see ")
	feed(m, landing(t, feed(m, tea.PasteMsg{Content: shot + "\n"})))
	frame := screenText(m)
	if !strings.Contains(frame, "was not attached") {
		t.Fatalf("the transcript does not say the file was not attached:\n%s", frame)
	}
	if !strings.Contains(frame, "see "+shot) || strings.Contains(frame, "[Pasted file:") {
		t.Fatalf("the draft does not hold the path as pasted:\n%s", frame)
	}
	runCmd(t, m, press(t, m, "enter"))
	if got := server.promptsSent(); !slices.Equal(got, []string{"see " + shot}) {
		t.Fatalf("the server got %q, want the path as pasted", got)
	}
}

func TestADeletedChipStaysDeleted(t *testing.T) {
	m, _ := openAttachModel(t, t.TempDir())
	shot := writeFile(t, filepath.Join(t.TempDir(), "shot.png"), "png")
	typeText(t, m, "keep ")
	land := feed(m, tea.PasteMsg{Content: shot})
	feed(m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	feed(m, landing(t, land))
	if got := m.editor.text(); got != "keep " {
		t.Fatalf("the draft is %q after its chip was deleted and its file landed", got)
	}
}

// TestAPastedFileAttachesAgainstTheViewHost covers the landing in host mode,
// where the working directory comes from the state the host rendered from.
func TestAPastedFileAttachesAgainstTheViewHost(t *testing.T) {
	work := t.TempDir()
	l := openHostLoop(t, &hostFactory{}, work, 100, 30)
	report := writeFile(t, filepath.Join(t.TempDir(), "report.txt"), "report")
	l.do(feed(l.m, tea.PasteMsg{Content: fileURI(report)}))
	l.until("[report.txt]")
	if got, err := os.ReadFile(filepath.Join(work, attachmentsDir, "report.txt")); err != nil || string(got) != "report" {
		t.Fatalf("the file did not land in the working directory: %q (%v)", got, err)
	}
}

// expand flattens a command the loop would run: a batch into its own
// commands, anything else into itself.
func expand(cmd tea.Cmd) []tea.Cmd {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		var flat []tea.Cmd
		for _, sub := range batch {
			flat = append(flat, expand(sub)...)
		}
		return flat
	}
	return []tea.Cmd{func() tea.Msg { return msg }}
}

// marked reads the runs a style marks on a row: the text between the
// style's own sequence and the reset that ends it, escapes inside
// stripped away.
func marked(row string, on string) []string {
	var out []string
	for {
		at := strings.Index(row, on)
		if at < 0 {
			return out
		}
		rest := row[at+len(on):]
		end := strings.Index(rest, "\x1b[24m\x1b[39m")
		if end < 0 {
			return out
		}
		out = append(out, ansi.Strip(rest[:end]))
		row = rest[end:]
	}
}

// TestTheReferenceMarkSurvivesWrappingAndLookalikes covers how a chip's
// reference is found: by the paste's own span, not by searching for the
// label's text — so a reference a wrap splits still marks whole, and a
// typed copy that reads the same never steals the mark.
func TestTheReferenceMarkSurvivesWrappingAndLookalikes(t *testing.T) {
	m, _ := openAttachModel(t, t.TempDir())
	// A reference longer than the draft's rows: neither row holds the
	// whole label, yet the mark covers it whole.
	id, _ := m.editor.attach("a-really-long-attachment-name.pdf", "/a-really-long-attachment-name.pdf")
	feed(m, attachmentMsg{id: id, path: "attachments/a-really-long-attachment-name.pdf"})
	size(t, m, 30, 24)
	var wrapped strings.Builder
	for _, row := range screen(m) {
		for _, run := range marked(row, m.editor.reference.String()) {
			wrapped.WriteString(run)
		}
	}
	if got := wrapped.String(); got != "[a-really-long-attachment-name.pdf]" {
		t.Errorf("the wrapped reference marked %q, want the whole label", got)
	}

	// A typed copy that reads exactly like the reference, earlier in the
	// draft: the mark lands on the chip, and the lookalike stays plain.
	m2, _ := openAttachModel(t, t.TempDir())
	typeText(t, m2, "[x.pdf] and then ")
	id2, _ := m2.editor.attach("x.pdf", "/x.pdf")
	feed(m2, attachmentMsg{id: id2, path: "attachments/x.pdf"})
	on := m2.editor.reference.String()
	for _, row := range screen(m2) {
		marks := marked(row, on)
		if len(marks) == 0 {
			continue
		}
		if len(marks) != 1 || marks[0] != "[x.pdf]" {
			t.Fatalf("the reference marked %q, want one [x.pdf] on the chip", marks)
		}
		prefix := ansi.Strip(row[:strings.Index(row, on)])
		if !strings.Contains(prefix, " and then ") {
			t.Errorf("the mark stole the typed lookalike: %q marked at %q", marks[0], prefix)
		}
	}
}

func TestAttachmentReferenceDeletesAsAChunk(t *testing.T) {
	m, _ := openAttachModel(t, t.TempDir())
	typeText(t, m, "keep ")
	id, _ := m.editor.attach("name.pdf", "/name.pdf")
	feed(m, attachmentMsg{id: id, path: "attachments/name.pdf"})
	if got := screenText(m); !strings.Contains(got, "keep [name.pdf]") {
		t.Fatalf("no display reference: %q", got)
	}
	if got := m.editor.text(); got != "keep [Pasted file: attachments/name.pdf]" {
		t.Fatalf("submit text = %q", got)
	}
	feed(m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	if got := m.editor.text(); got != "keep " {
		t.Fatalf("delete left %q", got)
	}
}
