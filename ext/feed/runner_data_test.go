package feed_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/cli-registry"
	"github.com/sdougbrown/poo/ext/feed"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
)

// dataInput is one input a data-carrying runner emitted: who sent it, what
// it says, the image it names, and the object the record carried.
type dataInput struct {
	from string
	text string
	// image is the image the message named, nil for a text-only one.
	image *feed.Image
	// data is the object the record carried, nil when it carried none.
	data json.RawMessage
}

// dataEmitted collects the inputs a data-carrying runner emits.
type dataEmitted struct {
	mu sync.Mutex
	// inputs are the inputs, in the order they were emitted.
	inputs []dataInput
	// refuse is what emit reports instead of accepting an input.
	refuse error
}

// emit accepts one input, or refuses it as the test asked.
func (e *dataEmitted) emit(from, text string, image *feed.Image, data json.RawMessage) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.refuse != nil {
		return e.refuse
	}
	e.inputs = append(e.inputs, dataInput{from: from, text: text, image: image, data: append(json.RawMessage(nil), data...)})
	return nil
}

// all returns the inputs emitted so far.
func (e *dataEmitted) all() []dataInput {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]dataInput(nil), e.inputs...)
}

// len is how many inputs were emitted.
func (e *dataEmitted) len() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.inputs)
}

// runWithData runs one attempt of the data-carrying runner in the
// background and returns what it emits, the cancel that stops it, and the
// channel the attempt's result arrives on.
func runWithData(t *testing.T, c executorCase, spec feed.Spec) (*dataEmitted, context.CancelFunc, chan error) {
	t.Helper()
	return startDataRun(t, feed.RunnerWithData(spec, c.require(t), envLookup()), t.TempDir())
}

// startDataRun starts a data-carrying runner in the directory it is given.
func startDataRun(t *testing.T, run feed.RunWithData, dir string) (*dataEmitted, context.CancelFunc, chan error) {
	t.Helper()
	got := &dataEmitted{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, dir, exec.SessionScope("sess-fixture"), got.emit, silent())
	}()
	return got, cancel, done
}

// recordFeed returns a feed whose command prints the records given, one
// line each, then waits to be stopped.
func recordFeed(t *testing.T, dir string, lines ...string) feed.Spec {
	t.Helper()
	path := filepath.Join(dir, "records.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("writing the fixture's records: %v", err)
	}
	return feed.Spec{
		Name:    "fixture",
		Command: []string{exec.BashPath(), "-c", `cat "$1"; sleep 60`, "feed", path},
	}
}

// jsonOf decodes a data object into a map, for a test that reads its keys.
func jsonOf(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	if raw == nil {
		return nil
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("the record's data is %q: %v", raw, err)
	}
	return value
}

// TestTheRunnerCarriesTheRecordsData covers the data seam: a record that
// names a data object reaches the session with it, a null data is no data,
// and a record that names none carries none.
func TestTheRunnerCarriesTheRecordsData(t *testing.T) {
	for _, c := range executorCases(t) {
		t.Run(c.name, func(t *testing.T) {
			got, cancel, done := runWithData(t, c, feed.Spec{Name: "structured", Command: []string{script(t, "data-record")}})
			waitFor(t, "the three messages", func() bool { return got.len() == 3 })
			cancel()
			if err := result(t, done); !errors.Is(err, context.Canceled) {
				t.Errorf("the cancelled attempt returned %v, want context.Canceled", err)
			}
			inputs := got.all()
			if len(inputs) != 3 {
				t.Fatalf("the attempt emitted %d inputs, want three", len(inputs))
			}
			structured := jsonOf(t, inputs[0].data)
			if inputs[0].from != "alice" || inputs[0].text != "the structured message" {
				t.Errorf("the first input is %+v, want the structured message from alice", inputs[0])
			}
			if structured["kind"] != "note" || structured["n"] != float64(3) {
				t.Errorf("the first input's data is %q, want the record's object", inputs[0].data)
			}
			if inputs[1].text != "the null data message" || inputs[1].data != nil {
				t.Errorf("the null data input is %+v, and a null data is no data", inputs[1])
			}
			if inputs[2].text != "the plain message" || inputs[2].data != nil {
				t.Errorf("the plain input is %+v, and a record that names no data carries none", inputs[2])
			}
		})
	}
}

// TestADataThatIsNotAnObjectFailsTheAttempt covers the protocol: the object
// beside the text is the data channel, so an array, a string, a number or a
// boolean there is the attempt's failure. The message before it stands, and
// the one after it is discarded.
func TestADataThatIsNotAnObjectFailsTheAttempt(t *testing.T) {
	for _, value := range []string{`[1, 2]`, `"a string"`, `7`, `true`} {
		t.Run(value, func(t *testing.T) {
			spec := feed.Spec{
				Name:    "baddata",
				Command: []string{script(t, "bad-data-value")},
				Env:     []cliregistry.EnvBinding{{Name: "FIXTURE_DATA", Value: value}},
			}
			for _, c := range executorCases(t) {
				t.Run(c.name, func(t *testing.T) {
					got, cancel, done := runWithData(t, c, spec)
					defer cancel()
					err := result(t, done)
					if err == nil {
						t.Fatal("the attempt accepted a data that is not an object")
					}
					if !strings.Contains(err.Error(), "data that is not an object") {
						t.Errorf("the attempt failed with %q, want it to name the data", err)
					}
					inputs := got.all()
					if len(inputs) != 1 || inputs[0].text != "the message before the failure" {
						t.Errorf("the attempt emitted %+v, want only the message before the failure", inputs)
					}
				})
			}
		})
	}
}

// TestTheOldRunnerDropsTheRecordsData covers the adapter: the runner whose
// emit has no place for data reads the same lines and delivers the same
// messages, and a record whose data is not an object still fails it, so the
// old seam keeps the protocol.
func TestTheOldRunnerDropsTheRecordsData(t *testing.T) {
	for _, c := range executorCases(t) {
		t.Run(c.name, func(t *testing.T) {
			got, cancel, done := start(t, c, feed.Spec{Name: "structured", Command: []string{script(t, "data-record")}}, silent())
			waitFor(t, "the three messages", func() bool { return got.len() == 3 })
			cancel()
			if err := result(t, done); !errors.Is(err, context.Canceled) {
				t.Errorf("the cancelled attempt returned %v, want context.Canceled", err)
			}
			want := []input{
				{from: "alice", text: "the structured message"},
				{text: "the null data message"},
				{text: "the plain message"},
			}
			inputs := got.all()
			if len(inputs) != len(want) {
				t.Fatalf("the attempt emitted %+v, want %+v", inputs, want)
			}
			for i := range want {
				if inputs[i] != want[i] {
					t.Errorf("the input %d is %+v, want %+v", i, inputs[i], want[i])
				}
			}
		})
	}
	// The old seam refuses a bad data too: the record's shape is the same.
	got := &emitted{refuse: nil}
	run := feed.Runner(feed.Spec{Name: "baddata", Command: []string{script(t, "bad-data")}}, bash.NewLocal(), envLookup())
	err := run(context.Background(), t.TempDir(), exec.SessionScope("sess-fixture"), got.emit, silent())
	if err == nil || !strings.Contains(err.Error(), "data that is not an object") {
		t.Fatalf("the old runner's attempt returned %v, want the data's refusal", err)
	}
	if n := got.len(); n != 1 {
		t.Errorf("the old runner emitted %d inputs, want only the message before the failure", n)
	}
}

// TestTheRunnerCarriesDataWithAnImage covers the two optional fields: a
// record may name both an image and a data object, and both reach the
// session.
func TestTheRunnerCarriesDataWithAnImage(t *testing.T) {
	dir := t.TempDir()
	spec := recordFeed(t, dir, `{"text": "the look", "from": "alice", "image": {"path": "shot.png", "media": "image/png"}, "data": {"kind": "note"}}`)
	got, cancel, done := runWithData(t, executorCase{executor: bash.NewLocal()}, spec)
	waitFor(t, "the message with its picture and data", func() bool { return got.len() == 1 })
	cancel()
	_ = result(t, done)
	inputs := got.all()
	if len(inputs) != 1 {
		t.Fatalf("the attempt emitted %d inputs, want the one message", len(inputs))
	}
	if inputs[0].image == nil || inputs[0].image.Path != "shot.png" || inputs[0].image.MediaType != "image/png" {
		t.Errorf("the input's image is %+v, want shot.png as image/png", inputs[0].image)
	}
	if kind := jsonOf(t, inputs[0].data)["kind"]; kind != "note" {
		t.Errorf("the input's data is %q, want the record's object", inputs[0].data)
	}
}
