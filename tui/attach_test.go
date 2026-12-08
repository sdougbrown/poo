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
	escaped := (&url.URL{Path: file}).EscapedPath()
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
			if !c.attaches && !strings.Contains(c.paste, "\n") && !strings.Contains(ansi.Strip(frame), strings.TrimSpace(c.paste)) {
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
	landFirst := feed(m, tea.PasteMsg{Content: "file://" + first + "\n"})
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
	want := "compare [Pasted file: attachments/shot-1.png] with [Pasted file: attachments/shot.png]"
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
	l.do(feed(l.m, tea.PasteMsg{Content: "file://" + report}))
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
