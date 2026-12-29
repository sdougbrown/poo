package tui

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/md5"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if status, ok := RunReceiver(); ok {
		os.Exit(status)
	}
	os.Exit(m.Run())
}

func encodedFrame(payload []byte) string {
	var buf bytes.Buffer
	z := zlib.NewWriter(&buf)
	_, _ = z.Write(payload)
	_ = z.Close()
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestReceiveReceiptRecognizesSplitLongSave(t *testing.T) {
	r := receiveReceipt{stage: "/tmp/" + strings.Repeat("stage/", 30) + "upload"}
	name := strings.Repeat("x", 255)
	_, _ = r.Write([]byte("\x1b[u\x1b[0JSaved " + r.stage + "/" + name + " to "))
	_, _ = r.Write([]byte(r.stage + "\r\n"))
	if !r.saved {
		t.Fatal("split save receipt was not recognized")
	}
}

func TestReceiveReceiptRecognizesCancelled(t *testing.T) {
	r := receiveReceipt{stage: "/tmp/stage"}
	_, _ = r.Write([]byte("\x1b[u\x1b[0JInterrupted\r\n"))
	if !r.cancelled || r.saved {
		t.Fatalf("the interrupted receipt read as cancelled=%v saved=%v", r.cancelled, r.saved)
	}
	// The line split across writes still reads.
	split := receiveReceipt{stage: "/tmp/stage"}
	_, _ = split.Write([]byte("\x1b[u\x1b[0JInterrupt"))
	_, _ = split.Write([]byte("ed\r\n"))
	if !split.cancelled {
		t.Fatal("the split interrupted receipt was not recognized")
	}
}

func TestReceiveTrzszFrames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("trzsz.TrzMain requires a Windows console handle rather than os.Pipe")
	}
	for _, tc := range []struct {
		name                            string
		badDigest, directory, cancelled bool
	}{
		{name: "attach"}, {name: "drag directory", directory: true}, {name: "bad digest", badDigest: true}, {name: "cancelled", cancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUX", "")
			if err := os.Unsetenv("TMUX"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			stdin, toChild, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			defer toChild.Close()
			fromChild, stdout, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer fromChild.Close()
			defer stdout.Close()
			// Windows pipes do not support deadlines; the receiver's own
			// context bounds the run there.
			if runtime.GOOS != "windows" {
				if err := fromChild.SetReadDeadline(time.Now().Add(8 * time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			r := &receiver{ctx: ctx, executable: exe, dir: t.TempDir(), directory: tc.directory, in: stdin, out: stdout, stderr: os.Stderr}
			done := make(chan error, 1)
			go func() { done <- r.Run() }()
			read := bufio.NewReader(fromChild)
			line := func() string {
				t.Helper()
				s, err := read.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			send := func(frame string) {
				t.Helper()
				if _, err := fmt.Fprintln(toChild, frame); err != nil {
					t.Fatal(err)
				}
			}
			want := func(s string) {
				t.Helper()
				if got := line(); got != s+"\n" {
					t.Fatalf("got %q, want %q", got, s)
				}
			}
			mode := "R"
			if tc.directory {
				mode = "D"
			}
			newline := `\r\n`
			if runtime.GOOS == "windows" {
				// Windows console newline translation can double the CR.
				newline = `\r?\r?\n`
			}
			grammar := regexp.MustCompile(`^\x1b\[s::TRZSZ:TRANSFER:` + mode + `:1\.2\.1:[0-9]{13}:[0-9]+` + newline + `$`)
			trigger := line()
			if runtime.GOOS == "windows" {
				// trzsz clears the Windows console before printing the
				// trigger, and the sequence carries no newline.
				trigger = strings.TrimPrefix(trigger, "\x1b[?1049h\x1b[H\x1b[2J")
			}
			if !grammar.MatchString(trigger) {
				t.Fatalf("trigger = %q", trigger)
			}
			send("#ACT:" + encodedFrame([]byte(`{"confirm":true,"newline":"\n","support_dir":true}`)))
			if tc.cancelled {
				// An interrupt during the transfer makes upstream print
				// its cancellation: the receiver exits quietly with
				// nothing landed.
				if _, err := toChild.Write([]byte{0x03}); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatalf("a cancelled transfer errored: %v", err)
				}
				if len(r.result.files) != 0 {
					t.Fatalf("a cancelled transfer landed %+v", r.result.files)
				}
				return
			}
			if got := line(); !strings.HasPrefix(got, "#CFG:") {
				t.Fatalf("config = %q", got)
			}
			send("#NUM:1")
			want("#SUCC:1")
			name := "example.txt"
			metadata := name
			if tc.directory {
				metadata = `{"path_id":0,"path_name":["example.txt"]}`
			}
			send("#NAME:" + encodedFrame([]byte(metadata)))
			want("#SUCC:" + encodedFrame([]byte(name)))
			payload := []byte("hello")
			send("#SIZE:5")
			want("#SUCC:5")
			send("#DATA:" + encodedFrame(payload))
			want("#SUCC:5")
			digest := md5.Sum(payload)
			if tc.badDigest {
				digest[0]++
			}
			send("#MD5:" + encodedFrame(digest[:]))
			if !tc.badDigest {
				want("#SUCC:" + encodedFrame(digest[:]))
				send("#EXIT:" + encodedFrame([]byte("done")))
			}
			if err := <-done; tc.badDigest {
				if err == nil || len(r.result.files) != 0 {
					t.Fatalf("partial transfer: %+v, %v", r.result, err)
				}
				return
			} else if err != nil {
				t.Fatal(err)
			}
			if len(r.result.files) != 1 {
				t.Fatalf("files = %+v", r.result.files)
			}
			path := r.result.files[0].path
			if data, err := os.ReadFile(filepath.Join(r.dir, path)); err != nil || !bytes.Equal(data, payload) {
				t.Fatalf("file = %q, %v", data, err)
			}
			m, _ := openAttachModel(t, r.dir)
			m.Update(r.result)
			if got := m.editor.text(); got != attachedLabel(path) {
				t.Fatalf("draft = %q", got)
			}
		})
	}
}
