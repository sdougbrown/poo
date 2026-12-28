package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/markdown"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestToolPanels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "theme.json")
	if err := os.WriteFile(path, []byte(`{"tool_marker":"> ","tool_header_bg":230,"tool_input_bg":231,"tool_output_bg":232,"tool_error_bg":233}`), 0600); err != nil {
		t.Fatal(err)
	}
	theme, err := loadTheme(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, outcome := range []string{"ok", "error"} {
		var tr transcript
		tr.setTheme(theme)
		tr.toolItem(protocol.HistoryItem{Type: "tool_call", RunID: "r", Handle: "h", Tool: "custom", Text: `{"prompt":"hello"}`})
		result := strings.Repeat("wide ", 16) + "end"
		tr.toolItem(protocol.HistoryItem{Type: "tool_result", RunID: "r", Handle: "h", Tool: "custom", Outcome: outcome, Text: result})
		tr.latestTool.Toggle()
		rows := tr.lines(32)
		if len(rows) < 7 || !strings.HasPrefix(ansi.Strip(rows[0]), "> custom") {
			t.Fatalf("unexpected tool: %q", rows)
		}
		for i, row := range rows {
			bg := "232"
			switch {
			case i == 0:
				bg = "230"
			case i <= 2:
				bg = "231"
			case outcome == "error":
				bg = "233"
			}
			if ansi.StringWidth(row) != 32 || !strings.Contains(row, "48;5;"+bg) {
				t.Errorf("row %d needs background %s across 32 cells: %q", i, bg, row)
			}
		}
		last := len(rows) - 1
		end := len(strings.TrimRight(ansi.Strip(rows[last]), " ")) - 1
		got, ok := tr.blocks[0].laid.copy(markdown.Span{StartY: 4, EndY: last, EndX: end})
		if !ok || ansi.Strip(got) != "  "+result {
			t.Errorf("copy through final glyph lost logical line: %q", got)
		}
	}
}

func TestToolErrorUsesOutputBackground(t *testing.T) {
	path := filepath.Join(t.TempDir(), "theme.json")
	if err := os.WriteFile(path, []byte(`{"tool_output_bg":232}`), 0600); err != nil {
		t.Fatal(err)
	}
	theme, err := loadTheme(path)
	if err != nil {
		t.Fatal(err)
	}
	var tr transcript
	tr.setTheme(theme)
	tr.toolItem(protocol.HistoryItem{Type: "tool_call", RunID: "r", Handle: "h", Tool: "custom", Text: `{"prompt":"hello"}`})
	result := strings.Repeat("wide ", 16) + "end"
	tr.toolItem(protocol.HistoryItem{Type: "tool_result", RunID: "r", Handle: "h", Tool: "custom", Outcome: "error", Text: result})
	tr.latestTool.Toggle()
	rows := tr.lines(32)
	if len(rows) < 7 {
		t.Fatalf("too few rows: %q", rows)
	}
	if !strings.Contains(ansi.Strip(rows[3]), "result:") || !strings.Contains(ansi.Strip(rows[len(rows)-1]), "end") {
		t.Fatalf("missing output label or wrapped result: %q", rows)
	}
	for _, row := range rows[3:] {
		if !strings.Contains(row, "48;5;232") {
			t.Errorf("failed result did not inherit the output background: %q", row)
		}
	}
}

func TestFeedWakeThemeRolesRestyle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "theme.json")
	if err := os.WriteFile(path, []byte(`{"transcript_feed":42,"transcript_feed_summary":43,"transcript_feed_label":44,"transcript_feed_body":45}`), 0600); err != nil {
		t.Fatal(err)
	}
	theme, err := loadTheme(path)
	if err != nil {
		t.Fatal(err)
	}
	var tr transcript
	tr.setTheme(theme)
	tr.feedDelivered(feedDelivery{origin: "feed:inbox", text: `<feed name="inbox" from="alice">the message</feed>`})
	tr.blocks[0].feed.toggle()
	rows := tr.lines(80)
	if len(rows) < 4 {
		t.Fatalf("too few rows: %q", rows)
	}
	for _, want := range []struct {
		row   int
		color string
	}{
		{0, "38;5;42"},
		{0, "38;5;43"},
		{1, "38;5;44"},
		{3, "38;5;45"},
	} {
		if !strings.Contains(rows[want.row], want.color) {
			t.Errorf("row %d lacks theme color %s: %q", want.row, want.color, rows[want.row])
		}
	}
}

func TestFeedWakeMarkerThemeOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "theme.json")
	for _, tc := range []struct{ doc, want string }{
		{`{"feed_marker":"» "}`, "» feed inbox"},
		{`{"feed_marker":""}`, "feed inbox"},
	} {
		if err := os.WriteFile(path, []byte(tc.doc), 0600); err != nil {
			t.Fatal(err)
		}
		theme, err := loadTheme(path)
		if err != nil {
			t.Fatal(err)
		}
		var tr transcript
		tr.setTheme(theme)
		tr.feedDelivered(feedDelivery{origin: "feed:inbox", text: `<feed name="inbox">the message</feed>`})
		line := ansi.Strip(tr.lines(80)[0])
		if !strings.HasPrefix(line, tc.want) {
			t.Errorf("%s: head = %q, want prefix %q", tc.doc, line, tc.want)
		}
		if tc.want == "feed inbox" && strings.Contains(line, "⇢") {
			t.Errorf("%s: hidden marker still drew: %q", tc.doc, line)
		}
	}
}

func TestThemeRoleOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "theme.json")
	if err := os.WriteFile(path, []byte(`{"green":0,"tool_added":"#123456","blue":12,"markdown_link_text":42}`), 0600); err != nil {
		t.Fatal(err)
	}
	theme, err := loadTheme(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := theme.Tokens["tool_success"]; got.Index == nil || *got.Index != 0 || got.RGB != "" {
		t.Errorf("success did not inherit the palette override: %+v", got)
	}
	if got := theme.Tokens["tool_added"]; got.RGB != "#123456" || got.Index != nil {
		t.Errorf("addition lost its own color: %+v", got)
	}
	style := themedStyle(theme.Tokens)
	if *style.Link.Color != "12" || *style.LinkText.Color != "42" {
		t.Errorf("link colors = %s, %s", *style.Link.Color, *style.LinkText.Color)
	}
}

func TestHostlessToolColorOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "theme.json")
	if err := os.WriteFile(path, []byte(`{"tool_error":"#123456"}`), 0600); err != nil {
		t.Fatal(err)
	}
	theme, err := loadTheme(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := theme.Tokens["tool_error"].RGB; got != "#123456" {
		t.Fatalf("tool error override = %q", got)
	}
}

func TestHostlessThemeOverrideChangesClientColorsOnlyForNamedTokens(t *testing.T) {
	dir := t.TempDir()
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	view := func() []string {
		rows := screen(m)
		var picked []string
		for _, row := range rows {
			if plain := ansi.Strip(row); strings.Contains(plain, "ask for something") || strings.Contains(plain, "a user line") || strings.Contains(plain, "a notice line") {
				picked = append(picked, row)
			}
		}
		return picked
	}
	m.transcript.user("a user line")
	m.fail("a notice line")
	base := view()
	if len(base) != 3 {
		t.Fatalf("missing editor or transcript lines: %q", base)
	}
	path := filepath.Join(dir, "theme.json")
	if err := os.WriteFile(path, []byte(`{"accent":"#12ab34", "muted":141}`), 0600); err != nil {
		t.Fatal(err)
	}
	theme, err := loadTheme(path)
	if err != nil {
		t.Fatal(err)
	}
	m.setTheme(theme)
	for i, row := range view() {
		want := "38;2;18;171;52"
		if strings.Contains(row, "a notice line") {
			want = "38;5;141"
		}
		if !strings.Contains(row, want) || ansi.Strip(row) != ansi.Strip(base[i]) {
			t.Errorf("row %q did not take %s while preserving its text (was %q)", row, want, base[i])
		}
	}
	if !sameToken(theme.Tokens["green"], baseTheme().Tokens["green"]) {
		t.Error("an unmentioned token changed")
	}
}

func TestThemeFileIsOptionalAndRejectsBadOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "theme.json")
	theme, err := loadTheme(path)
	if err != nil || !sameToken(theme.Tokens["accent"], baseTheme().Tokens["accent"]) {
		t.Fatalf("absent theme changed the defaults: %+v, %v", theme, err)
	}
	for _, tc := range []struct{ doc, want string }{
		{`{"not-a-token":16}`, `unknown token "not-a-token"`},
		{`{"tool_marker":null}`, "tool_marker needs a string"},
		{`{"feed_marker":null}`, "feed_marker needs a string"},
		{`{"feed_marker":42}`, "feed_marker needs a string"},
		{`{"accent":`, "theme.json"},
		{`{"muted":"green"}`, "0–255"},
	} {
		if err := os.WriteFile(path, []byte(tc.doc), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadTheme(path); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", tc.doc, err, tc.want)
		}
	}
}

func TestBuiltinFooterRetainsItsDataAndDropsSecondarySegmentsFirst(t *testing.T) {
	state := baseState("s1")
	input, cache := 350, 175
	state.Context.InputTokens = &input
	state.LastRequest = &protocol.LiveLastRequest{Input: &input, CacheRead: &cache}
	state.Usage = protocol.LiveUsage{Input: 10000, Output: 1000}
	state.Jobs["j1"] = protocol.LiveJob{Status: "running"}
	m, _ := openTestModel(t, &fakeServer{t: t, state: state}, nil)
	m.state.Git = &client.Git{Branch: "main"}
	rows := m.footerLines()
	if len(rows) != 2 {
		t.Fatalf("the footer drew %d rows, want the place above the model: %q", len(rows), rows)
	}
	for _, row := range rows {
		if strings.Contains(row, powerlineTransition) || strings.Contains(row, "\x1b[48;") {
			t.Errorf("the built-in footer still draws chips: %q", row)
		}
	}
	if got := ansi.Strip(rows[0]); !strings.HasPrefix(got, "⌂ work · ⎇ main") {
		t.Errorf("the place row is %q, want the folder and the branch", got)
	}
	for _, want := range []string{"gemma4 · low", "↑10k ↓1.0k", "ctx 350/1.0k 35%", "bg 1", "cache 50%"} {
		if !strings.Contains(ansi.Strip(rows[1]), want) {
			t.Errorf("the bottom row lost %q: %q", want, rows[1])
		}
	}
	for _, tc := range []struct {
		width                int
		place, placeAbsent   string
		bottom, bottomAbsent string
	}{
		{32, "⎇ main", "", "gemma4", "↑10k"},
		{12, "⌂ work", "main", "bg 1", "↑10k"},
		{6, "⌂ wo", "main", "bg 1", "35%"},
	} {
		m.width = tc.width
		rows := m.footerLines()
		place, bottom := ansi.Strip(rows[0]), ansi.Strip(rows[1])
		if !strings.Contains(place, tc.place) || (tc.placeAbsent != "" && strings.Contains(place, tc.placeAbsent)) {
			t.Errorf("width %d drew the place %q; wanted %q without %q", tc.width, place, tc.place, tc.placeAbsent)
		}
		if !strings.Contains(bottom, tc.bottom) || strings.Contains(bottom, tc.bottomAbsent) {
			t.Errorf("width %d drew the bottom %q; wanted %q without %q", tc.width, bottom, tc.bottom, tc.bottomAbsent)
		}
	}
}

// TestTheBuiltinFooterDrawsThePlaceAboveTheModel covers the hostless footer's
// rows at a fixed size: the folder and the branch above the model, which
// shares the bottom row with the right slot. A state that knows neither gives
// the body the row back, and a terminal too short for the body and both rows
// gives up the place row before the model's.
func TestTheBuiltinFooterDrawsThePlaceAboveTheModel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dir   string
		git   *client.Git
		place string
	}{
		{"a repository", "/work", &client.Git{Branch: "main", Staged: 1}, "⌂ work · ⎇ main +"},
		{"a detached head", "/work", &client.Git{}, "⌂ work"},
		{"no repository", "/work", nil, "⌂ work"},
		{"a branch with no directory", "", &client.Git{Branch: "main"}, "⎇ main"},
		{"neither", "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := baseState("s1")
			state.Session.WorkingDir = tc.dir
			m, _ := openTestModel(t, &fakeServer{t: t, state: state}, nil)
			m.state.Git = tc.git
			size(t, m, 80, 24)
			rows := screen(m)
			if bottom := ansi.Strip(rows[23]); !strings.HasPrefix(bottom, "gemma4 · low") || !strings.Contains(bottom, "ctx 1.0k") {
				t.Errorf("the bottom row is %q, want the model beside the right slot", bottom)
			}
			above := strings.TrimRight(ansi.Strip(rows[22]), " ")
			if above != tc.place {
				t.Errorf("the row above the model is %q, want %q", above, tc.place)
			}
			// The welcome takes the header's position in a fresh session's
			// frame, and its rendered rows come off the body.
			wantBody := 24 - 3 - 2 - renderedWelcomeRows(t, rows)
			if tc.place == "" {
				wantBody++
			}
			if got := m.bodyHeight(); got != wantBody {
				t.Errorf("the body is %d rows, want %d", got, wantBody)
			}

			size(t, m, 80, 5)
			short := screen(m)
			if !strings.HasPrefix(ansi.Strip(short[4]), "gemma4") {
				t.Errorf("a short terminal's last row is %q, want the model", short[4])
			}
			if tc.place != "" && strings.Contains(screenText(m), tc.place) {
				t.Errorf("a short terminal kept the place row:\n%s", screenText(m))
			}
		})
	}
}
