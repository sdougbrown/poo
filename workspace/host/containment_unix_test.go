//go:build linux

package host_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// containmentHelperScript is the controlled Unix helper fixture. It builds a
// parent -> child -> grandchild chain whose grandchild is in a separate
// session, plus an ordinary TERM-resistant child in the parent's process
// group. It reports the complete readiness record only after every descendant
// and the partial output are established, then blocks on a FIFO release.
const containmentHelperScript = `#!/bin/sh
set -u
role=$1
dir=$2
case "$role" in
parent)
  printf '%s\n' "$$" > "$dir/parent.pid"
  readlink /proc/self/ns/pid > "$dir/ns"
  sh "$0" child "$dir" &
  sh "$0" term "$dir" &
  IFS= read -r _ < "$dir/term.fifo"
  IFS= read -r _ < "$dir/child.fifo"
  printf 'partial output before ready\n'
  printf 'ready parent=%s term=%s child=%s grandchild=%s\n' "$$" "$(cat "$dir/term.pid")" "$(cat "$dir/child.pid")" "$(cat "$dir/grandchild.pid")" > "$dir/ready.tmp"
  mv "$dir/ready.tmp" "$dir/ready"
  IFS= read -r _ < "$dir/release.fifo"
  ;;
term)
  trap '' TERM
  printf '%s\n' "$$" > "$dir/term.pid"
  printf 'ready\n' > "$dir/term.fifo"
  exec sleep 300
  ;;
child)
  printf '%s\n' "$$" > "$dir/child.pid"
  setsid sh "$0" grandchild "$dir" < /dev/null > /dev/null 2>&1 &
  wait
  ;;
grandchild)
  trap '' TERM
  printf '%s\n' "$$" > "$dir/grandchild.pid"
  printf 'ready\n' > "$dir/child.fifo"
  exec sleep 300
  ;;
esac
`

// writeContainmentHelper installs the helper script and its FIFO fixture in
// the host root. The test creates the FIFOs before any command starts.
func writeContainmentHelper(t *testing.T, root string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "helper.sh"), []byte(containmentHelperScript), 0o700); err != nil {
		t.Fatalf("writing containment helper: %v", err)
	}
	for _, name := range []string{"term.fifo", "child.fifo", "release.fifo"} {
		path := filepath.Join(root, name)
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatalf("creating FIFO %s: %v", name, err)
		}
	}
}

// writeCleverLaunchHelper writes a script whose command is not the recognized
// top-level shorthand: it starts a setsid descendant, waits for its readiness,
// and exits. Namespace teardown owns the descendant after the call ends.
func writeCleverLaunchHelper(t *testing.T, root string) {
	t.Helper()
	const script = `#!/bin/sh
readlink /proc/self/ns/pid > clever.ns
setsid sh -c 'printf "%s\n" "$$" > clever.pid; printf ready > clever.fifo; exec sleep 300' < /dev/null > /dev/null 2>&1 &
IFS= read -r _ < clever.fifo
IFS= read -r _ < release.fifo
`
	if err := os.WriteFile(filepath.Join(root, "clever.sh"), []byte(script), 0o700); err != nil {
		t.Fatalf("writing clever launch helper: %v", err)
	}
	for _, name := range []string{"clever.fifo", "release.fifo"} {
		if err := syscall.Mkfifo(filepath.Join(root, name), 0o600); err != nil {
			t.Fatalf("creating clever FIFO %s: %v", name, err)
		}
	}
}

// readyRecord is the complete helper readiness line.
type readyRecord struct {
	parent     int
	term       int
	child      int
	grandchild int
}

func parseReadyRecord(text string) (readyRecord, error) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) != 5 || fields[0] != "ready" {
		return readyRecord{}, fmt.Errorf("malformed readiness record %q", text)
	}
	values := map[string]int{}
	for _, field := range fields[1:] {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			return readyRecord{}, fmt.Errorf("malformed readiness field %q", field)
		}
		number, err := strconv.Atoi(value)
		if err != nil || number <= 0 {
			return readyRecord{}, fmt.Errorf("malformed readiness PID %q", field)
		}
		values[key] = number
	}
	rec := readyRecord{parent: values["parent"], term: values["term"], child: values["child"], grandchild: values["grandchild"]}
	if rec.parent == 0 || rec.term == 0 || rec.child == 0 || rec.grandchild == 0 {
		return readyRecord{}, fmt.Errorf("incomplete readiness record %q", text)
	}
	return rec, nil
}

// tryReadReady returns the complete readiness record once the helper has
// atomically published it.
func tryReadReady(root string) (readyRecord, bool) {
	raw, err := os.ReadFile(filepath.Join(root, "ready"))
	if err != nil {
		return readyRecord{}, false
	}
	rec, err := parseReadyRecord(string(raw))
	return rec, err == nil
}

// awaitReadyRecord waits for the complete readiness record with a bounded
// diagnostic deadline.
func awaitReadyRecord(t *testing.T, root string) readyRecord {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		rec, ok := tryReadReady(root)
		if ok {
			return rec
		}
		if time.Now().After(deadline) {
			raw, err := os.ReadFile(filepath.Join(root, "ready"))
			t.Fatalf("helper readiness record %s is not complete within 15s: read %q (%v)", filepath.Join(root, "ready"), raw, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// procToken records the identity of one process. A live descendant must still
// have the same start time: a reused PID is not the process the helper started.
type procToken struct {
	pid   int
	start string
	ppid  int
	pgrp  int
	sid   int
}

// readProcToken reads the process identity from /proc/<pid>/stat.
func readProcToken(pid int) (procToken, bool, string) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return procToken{}, false, err.Error()
	}
	text := string(data)
	closeIdx := strings.LastIndexByte(text, ')')
	if closeIdx < 0 || closeIdx+2 >= len(text) {
		return procToken{}, false, "malformed stat"
	}
	fields := strings.Fields(text[closeIdx+2:])
	if len(fields) < 20 {
		return procToken{}, false, "short stat"
	}
	// fields[0] is field 3 (state); field 22 (starttime) is fields[19].
	if fields[0] == "Z" || fields[0] == "X" {
		return procToken{}, false, "state=" + fields[0]
	}
	ppid, err1 := strconv.Atoi(fields[1])
	pgrp, err2 := strconv.Atoi(fields[2])
	sid, err3 := strconv.Atoi(fields[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return procToken{}, false, "malformed ids"
	}
	return procToken{pid: pid, start: fields[19], ppid: ppid, pgrp: pgrp, sid: sid}, true, string(fields[0])
}

// tokenLive reports whether the same process is still alive. A zombie or a
// different start time at the same PID is not the original live descendant.
func tokenLive(tok procToken) bool {
	current, ok, _ := readProcToken(tok.pid)
	if !ok {
		return false
	}
	return current.start == tok.start
}

// waitTokensGone waits for every recorded descendant to become non-live
// within a bounded diagnostic deadline. A zombie or a reused start time is
// not live: this proves eventual non-liveness, not that the owner reaped the
// process before its terminal reply.
func waitTokensGone(t *testing.T, tokens map[string]procToken) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		live := ""
		for name, tok := range tokens {
			if tokenLive(tok) {
				live += fmt.Sprintf(" %s=%d", name, tok.pid)
			}
		}
		if live == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("descendants still live after 15s:%s", live)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// tokenCleanup records independently mapped, identity-checked fixture
// tokens and signals only the processes whose start time still matches.
// Registering it before launch gives every later assertion a cleanup path
// without ever signalling a numeric PID read from a file.
type tokenCleanup struct {
	mu     sync.Mutex
	tokens map[string]procToken
}

// registerTokenCleanup registers the mapped-token cleanup before launch.
func registerTokenCleanup(t *testing.T) *tokenCleanup {
	t.Helper()
	cleanup := &tokenCleanup{tokens: map[string]procToken{}}
	t.Cleanup(cleanup.kill)
	return cleanup
}

// add records one identity-checked token as soon as it is mapped.
func (c *tokenCleanup) add(name string, tok procToken) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens[name] = tok
}

// kill signals every recorded descendant that is still the same process.
// A missing process, a zombie or a reused start time is left alone.
func (c *tokenCleanup) kill() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, tok := range c.tokens {
		if tokenLive(tok) {
			_ = syscall.Kill(tok.pid, syscall.SIGKILL)
		}
	}
}

// lookupNamespaceToken maps a PID reported inside the sandbox PID
// namespace to the host process token: the host PID, its start time and its
// host ppid/pgrp/session. It matches both the namespace link and the deepest
// NSpid entry, so a reused PID cannot be mistaken for the descendant.
func lookupNamespaceToken(ns string, nsPID int) (procToken, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return procToken{}, fmt.Errorf("reading /proc: %w", err)
	}
	wantNS := strconv.Itoa(nsPID)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		link, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", pid))
		if err != nil || link != ns {
			continue
		}
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if !strings.HasPrefix(line, "NSpid:") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[len(fields)-1] == wantNS {
				token, ok, detail := readProcToken(pid)
				if !ok {
					return procToken{}, fmt.Errorf("namespace PID %d at host PID %d is not live: %s", nsPID, pid, detail)
				}
				return token, nil
			}
		}
	}
	return procToken{}, fmt.Errorf("no host process matches namespace %s PID %d", ns, nsPID)
}

// helperTokens reads every named descendant token from the readiness record,
// registers each mapped token with cleanup as soon as it is known, and only
// then asserts the fixture's shape, so an assertion failure still leaves
// cleanup armed for every mapped identity.
func helperTokens(t *testing.T, root string, rec readyRecord, cleanup *tokenCleanup) map[string]procToken {
	t.Helper()
	nsRaw, err := os.ReadFile(filepath.Join(root, "ns"))
	if err != nil {
		t.Fatalf("reading helper namespace: %v", err)
	}
	ns := strings.TrimSpace(string(nsRaw))
	order := []struct {
		name string
		pid  int
	}{
		{"parent", rec.parent},
		{"term", rec.term},
		{"child", rec.child},
		{"grandchild", rec.grandchild},
	}
	tokens := map[string]procToken{}
	var failures []string
	for _, entry := range order {
		token, err := lookupNamespaceToken(ns, entry.pid)
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		cleanup.add(entry.name, token)
		tokens[entry.name] = token
	}
	if len(failures) > 0 {
		t.Fatalf("mapping helper descendants: %s", strings.Join(failures, "; "))
	}
	if tokens["parent"].pid == tokens["child"].pid || tokens["child"].pid == tokens["grandchild"].pid || tokens["parent"].pid == tokens["grandchild"].pid {
		t.Fatalf("helper PIDs are not distinct: %+v", tokens)
	}
	if tokens["child"].ppid != tokens["parent"].pid {
		t.Fatalf("child ppid = %d, want parent %d", tokens["child"].ppid, tokens["parent"].pid)
	}
	if tokens["grandchild"].ppid != tokens["child"].pid {
		t.Fatalf("grandchild ppid = %d, want child %d", tokens["grandchild"].ppid, tokens["child"].pid)
	}
	if tokens["term"].ppid != tokens["parent"].pid {
		t.Fatalf("term child ppid = %d, want parent %d", tokens["term"].ppid, tokens["parent"].pid)
	}
	if tokens["grandchild"].sid == tokens["parent"].sid || tokens["grandchild"].pgrp == tokens["parent"].pgrp {
		t.Fatalf("grandchild did not leave the parent session/group: parent=%+v grandchild=%+v", tokens["parent"], tokens["grandchild"])
	}
	if tokens["grandchild"].sid != tokens["grandchild"].pid || tokens["grandchild"].pgrp != tokens["grandchild"].pid {
		t.Fatalf("grandchild is not its own session leader: %+v", tokens["grandchild"])
	}
	return tokens
}

// requireTermIgnored proves the ordinary child ignores SIGTERM.
func requireTermIgnored(t *testing.T, tok procToken) {
	t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", tok.pid))
	if err != nil {
		t.Fatalf("reading process %d status: %v", tok.pid, err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "SigIgn:") {
			value := strings.TrimSpace(strings.TrimPrefix(line, "SigIgn:"))
			mask, err := strconv.ParseUint(value, 16, 64)
			if err != nil {
				t.Fatalf("parsing SigIgn %q: %v", line, err)
			}
			if mask&(uint64(1)<<(15-1)) == 0 {
				t.Fatalf("ordinary child %d does not ignore SIGTERM: %q", tok.pid, line)
			}
			return
		}
	}
	t.Fatalf("process %d status has no SigIgn line", tok.pid)
}

// releaseHelper writes to the release FIFO the helper blocks on.
func releaseHelper(t *testing.T, root string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		file, err := os.OpenFile(filepath.Join(root, "release.fifo"), os.O_WRONLY, 0)
		if err != nil {
			done <- err
			return
		}
		_, writeErr := file.WriteString("release\n")
		closeErr := file.Close()
		if writeErr != nil {
			done <- writeErr
			return
		}
		done <- closeErr
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("releasing helper: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("releasing helper blocked for 5s")
	}
}

// TestTokenCleanupSignalsOnlyIdentityMatchedProcess proves the mapped-token
// cleanup never signals a process whose start time no longer matches, while
// it still stops the same identity it recorded. No numeric PID file is read.
func TestTokenCleanupSignalsOnlyIdentityMatchedProcess(t *testing.T) {
	sleeper := exec.Command("/bin/sleep", "300")
	if err := sleeper.Start(); err != nil {
		t.Skipf("cannot start a sleeper: %v", err)
	}
	waited := make(chan struct{})
	go func() {
		_ = sleeper.Wait()
		close(waited)
	}()
	t.Cleanup(func() {
		_ = sleeper.Process.Kill()
		<-waited
	})
	token, ok, detail := readProcToken(sleeper.Process.Pid)
	if !ok {
		t.Fatalf("reading the sleeper token: %s", detail)
	}
	reused := token
	reused.start = "0"
	(&tokenCleanup{tokens: map[string]procToken{"reused": reused}}).kill()
	if !tokenLive(token) {
		t.Fatal("cleanup signalled a process whose identity did not match")
	}
	(&tokenCleanup{tokens: map[string]procToken{"own": token}}).kill()
	deadline := time.Now().Add(5 * time.Second)
	for tokenLive(token) {
		if time.Now().After(deadline) {
			t.Fatal("cleanup did not signal the identity-matched process")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
