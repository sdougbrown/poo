package remotewire_test

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

// noncanonicalLines returns valid JSON record lines that exercise
// whitespace, escapes, unknown extension fields and a future record
// name.
func noncanonicalLines() [][]byte {
	return [][]byte{
		[]byte("  { \"record\" : \"session.created\" , \"seq\" : 1 , \"ts\" : \"2026-12-31T00:00:00Z\" ,\n  \"format\":\"poo-session-v0\", \"session_id\":\"s1\", \"mode\":\"logged\", \"created_at\":\"2026-12-31T00:00:00Z\",\n  \"extension\":{\"future\":[1,2,3]}, \"note\":\"caf\\u00e9 \\n \\t \\\" \\\\ \" }  "),
		[]byte("{\n  \"record\" : \"future.event.v9\" ,\n  \"seq\":2,\n  \"ts\":\"2026-12-31T00:00:01Z\",\n  \"unknown_extension\":{\"flag\":true,\"text\":\"a\\u00e9b\\/c\\nd\"},\n  \"escaped\":\"tab\\there \\u2603\"\n}\n"),
	}
}

// TestTheWirePreservesEncodedRecordBytes checks that record lines travel
// byte for byte through create, append and read documents.
func TestTheWirePreservesEncodedRecordBytes(t *testing.T) {
	lines := noncanonicalLines()
	header := lines[0]
	records := lines[1:]

	create := remotewire.CreateRequest{
		LeaseFields: remotewire.LeaseFields{OwnerID: "owner-1", PID: 42, Host: "host-1", TTLMS: 60000},
		Header:      header,
	}
	var gotCreate remotewire.CreateRequest
	roundTrip(t, create, &gotCreate)
	if !bytes.Equal(gotCreate.Header, header) {
		t.Fatalf("the create header changed:\n got %q\nwant %q", gotCreate.Header, header)
	}
	if gotCreate.OwnerID != "owner-1" || gotCreate.PID != 42 || gotCreate.Host != "host-1" || gotCreate.TTLMS != 60000 {
		t.Fatalf("the create lease fields changed: %+v", gotCreate.LeaseFields)
	}

	appendReq := remotewire.AppendRequest{
		Token:    "lease-token",
		BatchID:  "batch-1",
		FirstSeq: 2,
		Records:  records,
	}
	var gotAppend remotewire.AppendRequest
	roundTrip(t, appendReq, &gotAppend)
	assertBytes(t, "append", gotAppend.Records, records)

	response := remotewire.RecordsResponse{Records: lines}
	var gotResponse remotewire.RecordsResponse
	roundTrip(t, response, &gotResponse)
	assertBytes(t, "records", gotResponse.Records, lines)
	if !bytes.Contains(gotResponse.Records[1], []byte("future.event.v9")) {
		t.Fatalf("the future record name was lost: %q", gotResponse.Records[1])
	}
	if !bytes.Contains(gotResponse.Records[1], []byte("unknown_extension")) {
		t.Fatalf("the unknown extension field was lost: %q", gotResponse.Records[1])
	}
}

// TestTheWireRoundTripsEveryDocument checks the JSON shape of the shared
// vocabulary and its duration conversions.
func TestTheWireRoundTripsEveryDocument(t *testing.T) {
	success := remotewire.Envelope{OK: true, Result: json.RawMessage(`{"next_seq":3}`)}
	data, err := json.Marshal(success)
	if err != nil {
		t.Fatalf("marshalling the success envelope: %v", err)
	}
	var decoded remotewire.Envelope
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshalling the success envelope: %v", err)
	}
	if !decoded.OK || decoded.Error != nil || string(decoded.Result) != `{"next_seq":3}` {
		t.Fatalf("success envelope = %s, decoded %+v", data, decoded)
	}
	failure := remotewire.Envelope{OK: false, Error: &remotewire.Error{Code: remotewire.CodeUnauthorized, Message: "authentication required"}}
	data, err = json.Marshal(failure)
	if err != nil {
		t.Fatalf("marshalling the failure envelope: %v", err)
	}
	if strings.Contains(string(data), `"result"`) {
		t.Fatalf("the failure envelope carries a result: %s", data)
	}
	decoded = remotewire.Envelope{}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshalling the failure envelope: %v", err)
	}
	if decoded.OK || decoded.Error == nil || decoded.Error.Code != remotewire.CodeUnauthorized {
		t.Fatalf("failure envelope = %s, decoded %+v", data, decoded)
	}

	fields := remotewire.LeaseFields{OwnerID: "owner", PID: 7, TTLMS: 90_000}
	if got := fields.TTL(); got != 90*time.Second {
		t.Fatalf("lease fields TTL = %s, want 90s", got)
	}
	var setFields remotewire.LeaseFields
	setFields.SetTTL(2 * time.Minute)
	if setFields.TTLMS != 120_000 {
		t.Fatalf("lease fields set TTL = %d, want 120000", setFields.TTLMS)
	}
	noHost := remotewire.LeaseFields{OwnerID: "owner", PID: 7, TTLMS: 1}
	data, err = json.Marshal(noHost)
	if err != nil {
		t.Fatalf("marshalling lease fields: %v", err)
	}
	if strings.Contains(string(data), "host") {
		t.Fatalf("an empty host was not omitted: %s", data)
	}

	grant := remotewire.LeaseGrant{Token: "tok", ExpiresAt: time.Date(2026, 12, 31, 0, 5, 0, 0, time.UTC), Warning: "taken over"}
	grant.SetTTL(5 * time.Minute)
	var gotGrant remotewire.LeaseGrant
	roundTrip(t, grant, &gotGrant)
	if gotGrant.TTL() != 5*time.Minute || gotGrant.Warning != "taken over" || gotGrant.Token != "tok" || !gotGrant.ExpiresAt.Equal(grant.ExpiresAt) {
		t.Fatalf("lease grant changed: %+v", gotGrant)
	}

	var acquire remotewire.AcquireRequest
	acquire.LeaseFields = remotewire.LeaseFields{OwnerID: "owner", PID: 1, Host: "h", TTLMS: 1000}
	var gotAcquire remotewire.AcquireRequest
	roundTrip(t, acquire, &gotAcquire)
	if gotAcquire.OwnerID != "owner" || gotAcquire.PID != 1 || gotAcquire.Host != "h" || gotAcquire.TTLMS != 1000 {
		t.Fatalf("acquire request changed: %+v", gotAcquire.LeaseFields)
	}

	renew := remotewire.RenewRequest{Token: "tok"}
	renew.SetTTL(45 * time.Second)
	var gotRenew remotewire.RenewRequest
	roundTrip(t, renew, &gotRenew)
	if gotRenew.Token != "tok" || gotRenew.TTL() != 45*time.Second {
		t.Fatalf("renew request changed: %+v", gotRenew)
	}
	renewResp := remotewire.RenewResponse{ExpiresAt: grant.ExpiresAt}
	renewResp.SetTTL(3 * time.Minute)
	var gotRenewResp remotewire.RenewResponse
	roundTrip(t, renewResp, &gotRenewResp)
	if gotRenewResp.TTL() != 3*time.Minute || !gotRenewResp.ExpiresAt.Equal(grant.ExpiresAt) {
		t.Fatalf("renew response changed: %+v", gotRenewResp)
	}

	var release remotewire.ReleaseRequest
	roundTrip(t, remotewire.ReleaseRequest{Token: "tok"}, &release)
	if release.Token != "tok" {
		t.Fatalf("release request changed: %+v", release)
	}

	var appendResp remotewire.AppendResponse
	roundTrip(t, remotewire.AppendResponse{NextSeq: 9}, &appendResp)
	if appendResp.NextSeq != 9 {
		t.Fatalf("append response changed: %+v", appendResp)
	}

	meta := remotewire.MetadataResponse{Metadata: session.Metadata{SessionID: "s1", Mode: session.ModeLogged, CreatedAt: grant.ExpiresAt, WorkingDir: "/work"}}
	var gotMeta remotewire.MetadataResponse
	roundTrip(t, meta, &gotMeta)
	if gotMeta.Metadata.SessionID != "s1" || gotMeta.Metadata.Mode != session.ModeLogged || gotMeta.Metadata.WorkingDir != "/work" {
		t.Fatalf("metadata response changed: %+v", gotMeta.Metadata)
	}

	listing := session.Listing{ID: "s1", Name: "demo", Locked: true, Runs: 2, LastReason: "done", Size: 12, LastActivity: grant.ExpiresAt}
	var gotList remotewire.ListResponse
	roundTrip(t, remotewire.ListResponse{Sessions: []session.Listing{listing}}, &gotList)
	if len(gotList.Sessions) != 1 || gotList.Sessions[0].ID != "s1" || gotList.Sessions[0].Name != "demo" || !gotList.Sessions[0].Locked || gotList.Sessions[0].Runs != 2 {
		t.Fatalf("list response changed: %+v", gotList.Sessions)
	}

	policy := session.Policy{MaxAge: 2 * time.Hour, Keep: 3, DryRun: true}
	pruneReq := remotewire.PruneRequestFromPolicy(policy)
	var gotPruneReq remotewire.PruneRequest
	roundTrip(t, pruneReq, &gotPruneReq)
	gotPolicy, err := gotPruneReq.Policy()
	if err != nil {
		t.Fatalf("converting the prune request policy: %v", err)
	}
	if gotPolicy.MaxAge != policy.MaxAge || gotPolicy.Keep != policy.Keep || gotPolicy.DryRun != policy.DryRun || !gotPolicy.Now.IsZero() {
		t.Fatalf("prune policy = %+v, want %+v", gotPolicy, policy)
	}
	pruneResp := remotewire.PruneResponse{
		Deleted: []session.Listing{{ID: "gone"}},
		Skipped: []session.Listing{{ID: "kept", Locked: true}},
		Removed: []string{"stale.jsonl.tmp"},
	}
	var gotPruneResp remotewire.PruneResponse
	roundTrip(t, pruneResp, &gotPruneResp)
	if len(gotPruneResp.Deleted) != 1 || gotPruneResp.Deleted[0].ID != "gone" || len(gotPruneResp.Skipped) != 1 || !gotPruneResp.Skipped[0].Locked || len(gotPruneResp.Removed) != 1 || gotPruneResp.Removed[0] != "stale.jsonl.tmp" {
		t.Fatalf("prune response changed: %+v", gotPruneResp)
	}

	forkReq := remotewire.ForkRequest{AtSeq: 4, Build: core.BuildInfo{Name: "poo", Version: "1.0"}}
	var gotForkReq remotewire.ForkRequest
	roundTrip(t, forkReq, &gotForkReq)
	if gotForkReq.AtSeq != 4 || gotForkReq.Build.Name != "poo" || gotForkReq.Build.Version != "1.0" {
		t.Fatalf("fork request changed: %+v", gotForkReq)
	}
	forkResp := remotewire.ForkResponse{Metadata: meta.Metadata}
	var gotForkResp remotewire.ForkResponse
	roundTrip(t, forkResp, &gotForkResp)
	if gotForkResp.Metadata.SessionID != "s1" {
		t.Fatalf("fork response changed: %+v", gotForkResp.Metadata)
	}
}

// TestSessionPathsEscapeIDs checks that a session id occupies one path
// segment and that the TTL clamp matches the service bound.
func TestSessionPathsEscapeIDs(t *testing.T) {
	path := remotewire.SessionPath("a b/c", remotewire.RecordsSuffix)
	if path != "/v1/sessions/a%20b%2Fc/records" {
		t.Fatalf("session path = %q", path)
	}
	if got := remotewire.SessionPath("plain", ""); got != "/v1/sessions/plain" {
		t.Fatalf("metadata path = %q", got)
	}
	if got := remotewire.EscapeID("a/b"); got != "a%2Fb" {
		t.Fatalf("escaped id = %q", got)
	}
	if got := remotewire.ClampLeaseTTL(0); got != session.DefaultLeaseTTL {
		t.Fatalf("zero TTL clamps to %s, want the default", got)
	}
	if got := remotewire.ClampLeaseTTL(-time.Second); got != session.DefaultLeaseTTL {
		t.Fatalf("negative TTL clamps to %s, want the default", got)
	}
	if got := remotewire.ClampLeaseTTL(2 * time.Minute); got != 2*time.Minute {
		t.Fatalf("2m TTL clamps to %s, want 2m", got)
	}
	if got := remotewire.ClampLeaseTTL(time.Hour); got != remotewire.MaxServiceLeaseTTL {
		t.Fatalf("1h TTL clamps to %s, want the maximum", got)
	}
}

// TestLeaseTTLClampsMillisecondsBeforeConversion checks that a lease
// request is clamped in milliseconds before the multiplication, so an
// out-of-range value cannot wrap into a shorter duration.
func TestLeaseTTLClampsMillisecondsBeforeConversion(t *testing.T) {
	for _, ms := range []int64{18446744073710, math.MaxInt64} {
		if got := (remotewire.LeaseFields{TTLMS: ms}).TTL(); got != remotewire.MaxServiceLeaseTTL {
			t.Fatalf("LeaseFields TTL for %d ms = %s, want the maximum %s", ms, got, remotewire.MaxServiceLeaseTTL)
		}
		if got := (remotewire.RenewRequest{TTLMS: ms}).TTL(); got != remotewire.MaxServiceLeaseTTL {
			t.Fatalf("RenewRequest TTL for %d ms = %s, want the maximum %s", ms, got, remotewire.MaxServiceLeaseTTL)
		}
	}
	for _, tc := range []struct {
		ms   int64
		want time.Duration
	}{
		{0, session.DefaultLeaseTTL},
		{-1, session.DefaultLeaseTTL},
		{1, time.Millisecond},
		{300_000, remotewire.MaxServiceLeaseTTL},
		{300_001, remotewire.MaxServiceLeaseTTL},
	} {
		if got := (remotewire.LeaseFields{TTLMS: tc.ms}).TTL(); got != tc.want {
			t.Fatalf("LeaseFields TTL for %d ms = %s, want %s", tc.ms, got, tc.want)
		}
		if got := (remotewire.RenewRequest{TTLMS: tc.ms}).TTL(); got != tc.want {
			t.Fatalf("RenewRequest TTL for %d ms = %s, want %s", tc.ms, got, tc.want)
		}
	}
	if got := (remotewire.LeaseGrant{TTLMS: math.MaxInt64}).TTL(); got != time.Duration(math.MaxInt64) {
		t.Fatalf("LeaseGrant TTL for an overflowing ms value = %s, want the duration maximum", got)
	}
	if got := (remotewire.RenewResponse{TTLMS: math.MaxInt64}).TTL(); got != time.Duration(math.MaxInt64) {
		t.Fatalf("RenewResponse TTL for an overflowing ms value = %s, want the duration maximum", got)
	}
}

// TestPrunePolicyRefusesAnUnrepresentableMaxAge checks that a retention
// age whose millisecond conversion overflows is refused instead of
// wrapping into a shorter retention.
func TestPrunePolicyRefusesAnUnrepresentableMaxAge(t *testing.T) {
	maxMS := int64(math.MaxInt64 / int64(time.Millisecond))
	for _, ms := range []int64{18446744073710, math.MaxInt64, -maxMS - 1, math.MinInt64} {
		if _, err := (remotewire.PruneRequest{MaxAgeMS: ms}).Policy(); err == nil {
			t.Fatalf("Policy accepted max_age_ms %d, want a refusal", ms)
		}
	}
	policy, err := (remotewire.PruneRequest{MaxAgeMS: maxMS, Keep: 2}).Policy()
	if err != nil {
		t.Fatalf("Policy refused the maximum representable max_age_ms %d: %v", maxMS, err)
	}
	if policy.MaxAge != time.Duration(maxMS)*time.Millisecond || policy.Keep != 2 {
		t.Fatalf("boundary policy = %+v", policy)
	}
	policy, err = (remotewire.PruneRequest{MaxAgeMS: -maxMS}).Policy()
	if err != nil {
		t.Fatalf("Policy refused the minimum representable max_age_ms %d: %v", -maxMS, err)
	}
	if policy.MaxAge != -(time.Duration(maxMS) * time.Millisecond) {
		t.Fatalf("minimum boundary MaxAge = %s", policy.MaxAge)
	}
}

func roundTrip(t *testing.T, in, out any) {
	t.Helper()
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshalling %T: %v", in, err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatalf("unmarshalling %T from %s: %v", out, data, err)
	}
}

func assertBytes(t *testing.T, what string, got, want [][]byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s has %d lines, want %d", what, len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("%s line %d changed:\n got %q\nwant %q", what, i, got[i], want[i])
		}
	}
}
