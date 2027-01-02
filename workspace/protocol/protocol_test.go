package protocol_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/workspace/protocol"
)

func TestParseAddress(t *testing.T) {
	valid := []struct {
		raw    string
		scheme string
		target string
	}{
		{"unix:///tmp/ws.sock", "unix", "/tmp/ws.sock"},
		{"unix:///srv/poo/workspace.sock", "unix", "/srv/poo/workspace.sock"},
		{"unix:///tmp/ws%23.sock", "unix", "/tmp/ws#.sock"},
		{"unix:///tmp/ws%25.sock", "unix", "/tmp/ws%.sock"},
		{"unix:///tmp/ws%3F.sock", "unix", "/tmp/ws?.sock"},
		{"tcp://127.0.0.1:8080", "tcp", "127.0.0.1:8080"},
		{"tcp://localhost:0", "tcp", "localhost:0"},
		{"tcp://[::1]:443", "tcp", "[::1]:443"},
		{"tcp://example.com:65535", "tcp", "example.com:65535"},
	}
	for _, tt := range valid {
		addr, err := protocol.ParseAddress(tt.raw)
		if err != nil {
			t.Errorf("ParseAddress(%q) error: %v", tt.raw, err)
			continue
		}
		if addr.Scheme != tt.scheme || addr.Target != tt.target {
			t.Errorf("ParseAddress(%q) = %+v, want scheme=%q target=%q", tt.raw, addr, tt.scheme, tt.target)
		}
	}
	invalid := []string{
		"",
		"unix://",
		"unix://relative.sock",
		"unix:///tmp/ws.sock?x=1",
		"unix:///tmp/ws.sock?",
		"unix:///tmp/ws.sock#frag",
		"unix:///tmp/ws.sock#",
		"unix://user@/tmp/ws.sock",
		"unix://host/tmp/ws.sock",
		"unix:/tmp/ws.sock",
		"tcp://",
		"tcp://127.0.0.1",
		"tcp://:8080",
		"tcp://127.0.0.1:abc",
		"tcp://127.0.0.1:65536",
		"tcp://127.0.0.1:/v1",
		"tcp://user@127.0.0.1:80",
		"tcp://127.0.0.1:80?x=1",
		"tcp://127.0.0.1:80?",
		"tcp://127.0.0.1:80#frag",
		"tcp://127.0.0.1:80#",
		"tcp://127.0.0.1:80/",
		"http://127.0.0.1:80",
		"unix:///tmp/ws\n.sock",
		"unix:///tmp/ws%0A.sock",
		"unix:///tmp/ws%00.sock",
		"unix:///tmp/ws%7F.sock",
	}
	for _, raw := range invalid {
		if addr, err := protocol.ParseAddress(raw); err == nil {
			t.Errorf("ParseAddress(%q) = %+v, want error", raw, addr)
		}
	}
}

func TestBearerHeaderFormat(t *testing.T) {
	header := protocol.AuthorizationHeader("secret-token")
	if header != "Bearer secret-token" {
		t.Fatalf("AuthorizationHeader = %q", header)
	}
	credential, ok := protocol.BearerCredential(header)
	if !ok || credential != "secret-token" {
		t.Fatalf("BearerCredential = %q, %v", credential, ok)
	}
	for _, bad := range []string{"", "Bearer ", "Bearer", "Token abc", "bearer abc", "Bearer a\nb"} {
		if _, ok := protocol.BearerCredential(bad); ok {
			t.Errorf("BearerCredential(%q) accepted", bad)
		}
	}
}

func TestCallResponseRequiresPresentResultText(t *testing.T) {
	valid := []string{
		`{"result":{"text":"ok"}}`,
		`{"result":{"text":""}}`,
	}
	for _, body := range valid {
		var out protocol.CallResponse
		if err := protocol.Decode(strings.NewReader(body), 1024, &out); err != nil {
			t.Errorf("Decode(%s) error: %v", body, err)
		}
	}
	invalid := []string{
		`null`,
		`{}`,
		`{"result":null}`,
		`{"result":{}}`,
		`{"result":{"text":null}}`,
		`{"result":{"text":1}}`,
		`{"result":{"text":"ok"},"extra":true}`,
		`{"extra":true,"result":{"text":"ok"}}`,
		`{"result":{"text":"ok","extra":1}}`,
	}
	for _, body := range invalid {
		var out protocol.CallResponse
		if err := protocol.Decode(strings.NewReader(body), 1024, &out); err == nil {
			t.Errorf("Decode(%s) = %+v, want error", body, out)
		}
	}
}

func TestDecodeStrictLimits(t *testing.T) {
	var info protocol.InfoRequest
	if err := protocol.Decode(strings.NewReader(`{"version":1,"path":"sub"}`), 1024, &info); err != nil {
		t.Fatalf("valid decode: %v", err)
	}
	if info.Version != 1 || info.Path != "sub" {
		t.Fatalf("decoded = %+v", info)
	}
	cases := []struct {
		name  string
		body  string
		limit int64
		want  error
	}{
		{"unknown field", `{"version":1,"extra":true}`, 1024, nil},
		{"trailing json", `{"version":1}{"version":2}`, 1024, nil},
		{"trailing junk", `{"version":1} junk`, 1024, nil},
		{"empty", ``, 1024, nil},
		{"oversize", `{"version":1,"path":"` + strings.Repeat("a", 128) + `"}`, 32, protocol.ErrTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got protocol.InfoRequest
			err := protocol.Decode(strings.NewReader(tc.body), tc.limit, &got)
			if err == nil {
				t.Fatalf("decode succeeded: %+v", got)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if tc.want == nil && errors.Is(err, protocol.ErrTooLarge) {
				t.Fatalf("error = %v, want non-size rejection", err)
			}
		})
	}
	if _, err := protocol.Encode(protocol.InfoRequest{Version: 1, Path: strings.Repeat("a", 64)}, 16); !errors.Is(err, protocol.ErrTooLarge) {
		t.Fatalf("Encode oversize error = %v", err)
	}
	data, err := protocol.Encode(protocol.CallResponse{Result: protocol.Result{Text: "ok"}}, protocol.MaxResponseBytes)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var out protocol.CallResponse
	if err := json.Unmarshal(data, &out); err != nil || out.Result.Text != "ok" {
		t.Fatalf("round trip = %+v, %v", out, err)
	}
}
