package eval

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestReplayDeliversAJobResultInAWokenRun covers the replay item:
// a job result that reached the model in a woken run is delivered again,
// so the run the recording woke is the run the replay wakes.
func TestReplayDeliversAJobResultInAWokenRun(t *testing.T) {
	path := writeLog(t,
		`{"record":"session.created","seq":1,"ts":"2026-10-20T00:00:00Z","format":"poo-session-v0","session_id":"s","context_limit":32768,"tools_mode":"native","model":{"id":"m"}}`,
		`{"record":"run.started","seq":2,"ts":"2026-10-20T00:00:00Z","run_id":"r1","trigger":"prompt","tools_mode":"native","model_id":"m"}`,
		`{"record":"message","seq":3,"ts":"2026-10-20T00:00:00Z","run_id":"r1","turn":1,"origin":"model","role":"assistant","content":[{"kind":"text","text":"first"}]}`,
		`{"record":"job.started","seq":4,"ts":"2026-10-20T00:00:00Z","session_id":"s","job":"j1","handle":"r1","tool":"echo","run_id":"r1"}`,
		`{"record":"job.ended","seq":5,"ts":"2026-10-20T00:00:01Z","session_id":"s","job":"j1","handle":"r1","tool":"echo","run_id":"r1","outcome":"ok","input_id":"s-ji1","text":"the job's output"}`,
		`{"record":"run.started","seq":6,"ts":"2026-10-20T00:00:02Z","run_id":"r2","trigger":"job","tools_mode":"native","model_id":"m"}`,
		`{"record":"message","seq":7,"ts":"2026-10-20T00:00:02Z","run_id":"r2","turn":1,"origin":"model","role":"assistant","content":[{"kind":"tool_call","tool_call_id":"c1","name":"echo","arguments":{}}]}`,
		`{"record":"message","seq":8,"ts":"2026-10-20T00:00:03Z","run_id":"r2","turn":2,"origin":"model","role":"assistant","content":[{"kind":"text","text":"done"}]}`,
		`{"record":"run.settled","seq":9,"ts":"2026-10-20T00:00:03Z","run_id":"r2","reason":"end_turn","detail":{"source":"end_turn"},"turns":2}`,
	)
	res, err := Replay(path, ReplayOptions{})
	if err != nil {
		t.Fatalf("replaying: %v", err)
	}
	if len(res.Jobs) != 1 {
		t.Fatalf("the replay delivered %d job results, want 1: %v", len(res.Jobs), res.Jobs)
	}
	if !strings.Contains(res.Jobs[0], "the job's output") {
		t.Errorf("the delivered job result is %q, want the recorded text", res.Jobs[0])
	}
	if !res.Match {
		t.Errorf("the replay's calls differ from the recording: %v", res.Differences)
	}
}

// TestReplayKeepsTheOutsideSource covers the wake marker: the log carries
// outside_source, and the replay delivers the result the way the recording
// did, as outside data rather than a finished job.
func TestReplayKeepsTheOutsideSource(t *testing.T) {
	path := writeLog(t,
		`{"record":"session.created","seq":1,"ts":"2026-10-20T00:00:00Z","format":"poo-session-v0","session_id":"s","context_limit":32768,"tools_mode":"native","model":{"id":"m"}}`,
		`{"record":"run.started","seq":2,"ts":"2026-10-20T00:00:00Z","run_id":"r1","trigger":"prompt","tools_mode":"native","model_id":"m"}`,
		`{"record":"message","seq":3,"ts":"2026-10-20T00:00:00Z","run_id":"r1","turn":1,"origin":"model","role":"assistant","content":[{"kind":"text","text":"first"}]}`,
		`{"record":"job.started","seq":4,"ts":"2026-10-20T00:00:00Z","session_id":"s","job":"j1","handle":"r1","tool":"wake","run_id":"r1"}`,
		`{"record":"job.ended","seq":5,"ts":"2026-10-20T00:00:01Z","session_id":"s","job":"j1","handle":"r1","tool":"wake","outside_source":"wake","run_id":"r1","outcome":"ok","input_id":"s-ji1","text":"the wake's payload"}`,
		`{"record":"run.started","seq":6,"ts":"2026-10-20T00:00:02Z","run_id":"r2","trigger":"job","tools_mode":"native","model_id":"m"}`,
		`{"record":"message","seq":7,"ts":"2026-10-20T00:00:02Z","run_id":"r2","turn":1,"origin":"model","role":"assistant","content":[{"kind":"tool_call","tool_call_id":"c1","name":"echo","arguments":{}}]}`,
		`{"record":"message","seq":8,"ts":"2026-10-20T00:00:03Z","run_id":"r2","turn":2,"origin":"model","role":"assistant","content":[{"kind":"text","text":"done"}]}`,
		`{"record":"run.settled","seq":9,"ts":"2026-10-20T00:00:03Z","run_id":"r2","reason":"end_turn","detail":{"source":"end_turn"},"turns":2}`,
	)
	res, err := Replay(path, ReplayOptions{})
	if err != nil {
		t.Fatalf("replaying: %v", err)
	}
	if len(res.Jobs) != 1 {
		t.Fatalf("the replay delivered %d job results, want 1: %v", len(res.Jobs), res.Jobs)
	}
	if !strings.Contains(res.Jobs[0], `<outside source="wake"`) {
		t.Errorf("the delivered result is %q, want the wake wrapper", res.Jobs[0])
	}
	if !res.Match {
		t.Errorf("the replay's calls differ from the recording: %v", res.Differences)
	}
}

// TestAJobResultsImageDecodesFromTheLog covers the log's own tag: a picture
// written by the runner is read back by a replay, so a rename of the field
// cannot silently empty every recorded result.
func TestAJobResultsImageDecodesFromTheLog(t *testing.T) {
	line := `{"record":"job.ended","job":"j1","input_id":"s1-ji1","text":"read: shot.png",` +
		`"attachments":[{"media_type":"image/png","data":"iVBORw=="}]}`
	var rec LogRecord
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		t.Fatalf("decoding the record: %v", err)
	}
	if len(rec.Attachments) != 1 {
		t.Fatalf("the record holds %d attachments, want one", len(rec.Attachments))
	}
	if rec.Attachments[0].MediaType != "image/png" {
		t.Errorf("the media type is %q, want image/png", rec.Attachments[0].MediaType)
	}
	if string(rec.Attachments[0].Data) != "\x89PNG" {
		t.Errorf("the bytes are %v, want the picture's", rec.Attachments[0].Data)
	}
}
