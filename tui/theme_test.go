package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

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
	footer := m.footerLine()
	if strings.Contains(footer, powerlineTransition) || strings.Contains(footer, "\x1b[48;") {
		t.Errorf("the built-in footer still draws chips: %q", footer)
	}
	for _, want := range []string{"gemma4 · low", "work", "main", "↑10k ↓1.0k", "ctx 350/1.0k 35%", "bg 1", "cache 50%"} {
		if !strings.Contains(ansi.Strip(footer), want) {
			t.Errorf("the footer lost %q: %q", want, footer)
		}
	}
	for _, tc := range []struct {
		width        int
		want, absent string
	}{{32, "gemma4", "work"}, {16, "bg 1", "↑10k"}, {6, "bg 1", "35%"}} {
		m.width = tc.width
		row := ansi.Strip(m.footerLine())
		if !strings.Contains(row, tc.want) || strings.Contains(row, tc.absent) {
			t.Errorf("width %d drew %q; wanted %q without %q", tc.width, row, tc.want, tc.absent)
		}
	}
}
