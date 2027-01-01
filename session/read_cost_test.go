package session

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// countingCodec counts the records it decodes.
type countingCodec struct {
	JSONLCodec
	decoded int
}

func (c *countingCodec) Decode(line []byte) (core.Record, error) {
	c.decoded++
	return c.JSONLCodec.Decode(line)
}

// TestALoadDecodesEachRecordOnce covers the cost of a load: the records on
// disk are decoded once, and after a recovery only what it wrote is read.
func TestALoadDecodesEachRecordOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		settled bool
	}{{"settled", true}, {"recovered", false}} {
		t.Run(tc.name, func(t *testing.T) {
			dir, store := newTestStore(t)
			ctx := context.Background()
			if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			if err := store.Append(ctx, runStarted("r1")); err != nil {
				t.Fatalf("appending: %v", err)
			}
			if tc.settled {
				if err := store.Append(ctx, &core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run.settled"), RunID: "r1", Reason: core.ReasonEndTurn}); err != nil {
					t.Fatalf("appending: %v", err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatalf("closing the store: %v", err)
			}

			codec := &countingCodec{}
			reopened, err := NewStore(dir, WithCodec(codec))
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			defer reopened.Close()
			loaded, err := reopened.Load(ctx, "s1")
			if err != nil {
				t.Fatalf("loading: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "s1.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			onDisk := bytesLines(data)
			if len(loaded.Records) != len(onDisk) || codec.decoded != len(onDisk) {
				t.Errorf("the load returned %d records from %d decodes, want %d of each", len(loaded.Records), codec.decoded, len(onDisk))
			}
			for i, rec := range loaded.Records {
				if rec.Meta().Seq != int64(i+1) {
					t.Errorf("record %d has sequence %d", i, rec.Meta().Seq)
				}
			}
			last, ok := loaded.Records[len(loaded.Records)-1].(*core.RunSettledRecord)
			if !ok || last.RunID != "r1" {
				t.Errorf("the last record is %T, want the run's settlement", loaded.Records[len(loaded.Records)-1])
			}
		})
	}
}

// TestTheMetadataReadStopsAtTheHeader covers the cost of a metadata read: it
// does not grow with the log.
func TestTheMetadataReadStopsAtTheHeader(t *testing.T) {
	dir, store := newTestStore(t)
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	const size = 16 << 20
	f, err := os.OpenFile(filepath.Join(dir, "s1.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Repeat("x", size) + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := MetadataOf(dir, "s1"); err != nil {
		t.Fatalf("reading the metadata: %v", err)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > size/2 {
		t.Errorf("the read allocated %d bytes for a %d byte log", got, size)
	}
}

// TestTheRecordPrefixAgreesWithADecode covers the scan's shortcut: every
// record the codec writes yields the name and timestamp a full decode does.
func TestTheRecordPrefixAgreesWithADecode(t *testing.T) {
	const ts = "2026-12-31T01:02:03.000000004Z"
	for name, newRecord := range recordTypes {
		rec := newRecord()
		meta := rec.Meta()
		meta.Record, meta.Seq, meta.TS = name, 7, ts
		line, err := NewCodec().Encode(rec)
		if err != nil {
			t.Fatalf("encoding %s: %v", name, err)
		}
		gotName, gotTS, ok := recordPrefix(line)
		if !ok || gotName != name || gotTS != ts {
			t.Errorf("the prefix of %s is %q, %q, %v", name, gotName, gotTS, ok)
		}
	}
}

// TestTheRecordPrefixRefusesOtherShapes covers the lines the shortcut leaves
// to a full decode.
func TestTheRecordPrefixRefusesOtherShapes(t *testing.T) {
	for _, line := range []string{
		``,
		`null`,
		`{"seq":1,"record":"message","ts":"t"}`,
		`{"record": "message","seq":1,"ts":"t"}`,
		`{"record":"message","seq":1,"extra":"x","ts":"t"}`,
		`{"record":"mess\u0061ge","seq":1,"ts":"t"}`,
		`{"record":"message","seq":1,"ts":"\u0074"}`,
	} {
		if name, ts, ok := recordPrefix([]byte(line)); ok {
			t.Errorf("the prefix of %q is %q, %q; want it refused", line, name, ts)
		}
	}
	reordered := `{"seq":2,"ts":"2026-12-31T00:00:00Z","record":"run.started","run_id":"r1"}`
	rec, err := NewCodec().Decode([]byte(reordered))
	if err != nil || rec.Meta().Record != "run.started" {
		t.Errorf("decoding a reordered line returned %v, %v", rec, err)
	}
}

// TestADamagedLineIsNotAnUnknownRecord covers the two failures a decode
// tells apart: a line that is not JSON, and a whole record with a name this
// build does not know.
func TestADamagedLineIsNotAnUnknownRecord(t *testing.T) {
	for line, want := range map[string]string{
		`{"record":"messagX","seq":2,"ts":"t",`: CodeCorruptLog,
		`{"record":"messagX","seq":2,"ts":"t"}`: CodeCodecMismatch,
	} {
		_, err := NewCodec().Decode([]byte(line))
		if code, _ := CodeOf(err); code != want {
			t.Errorf("decoding %s failed with %q, want %q", line, code, want)
		}
	}
}
