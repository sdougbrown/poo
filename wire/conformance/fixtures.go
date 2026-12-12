package conformance

import (
	"bytes"
	"encoding/json"
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

// The fixture recorder: the raw lines of a conformance run, for the
// language-neutral fixtures the published schema ships beside.
//
// POO_RECORD_FIXTURES names the NDJSON file a run records into. The
// suite writes every line the client and the binary exchange, in the
// order the run produced them, so a client in another language can
// test its decoding against lines a real run produced. Recording is a
// developer's step — CI validates the checked-in file instead — so a
// run without the variable records nothing, and a file that exists is
// refused rather than truncated: a recording that quietly replaced the
// checked-in coverage with the last suite's lines would lose what the
// file held. Remove the file first to record over it.
//
// A line that is not JSON is not recorded: it carries nothing a
// decoder can be tested with.

// fixtureMu guards fixtureWatcher: the client's reader goroutines read
// it for every line, and a run that stops recording or a run that
// starts one writes it.
var fixtureMu sync.RWMutex

// fixtureWatcher is the recorder the run's lines go to. It is nil
// unless a run records fixtures.
var fixtureWatcher func(line []byte)

// watchFixture installs the recorder the run's lines go to, replacing
// whatever a previous run installed.
func watchFixture(watch func(line []byte)) {
	fixtureMu.Lock()
	defer fixtureMu.Unlock()
	fixtureWatcher = watch
}

// recordFixtureLine hands one line to the recorder, when a run is
// recording.
func recordFixtureLine(line []byte) {
	fixtureMu.RLock()
	watch := fixtureWatcher
	fixtureMu.RUnlock()
	if watch != nil {
		watch(line)
	}
}

// startFixtureRecording opens the file POO_RECORD_FIXTURES names and
// records every line of the run into it.
func startFixtureRecording(t *testing.T) {
	t.Helper()
	path := os.Getenv("POO_RECORD_FIXTURES")
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatalf("opening the fixture file %s: %v — remove the file first, so a recording never quietly replaces one", path, err)
	}
	var mu sync.Mutex
	var closed atomic.Bool
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		closed.Store(true)
		_ = file.Close()
	})
	watchFixture(func(line []byte) {
		trimmed := bytes.TrimSpace(line)
		if !json.Valid(trimmed) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if closed.Load() {
			// The run ended while a reader goroutine was still
			// delivering: the file is closed, and the line is dropped.
			return
		}
		if _, err := file.Write(append(trimmed, '\n')); err != nil {
			t.Errorf("writing the fixture file: %v", err)
		}
	})
}

// stopFixtureRecording removes the recorder, so a test that runs two
// suites never records the second run into the first's file.
func stopFixtureRecording() {
	watchFixture(nil)
}
