package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"charm.land/lipgloss/v2"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/configdir"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/internal/toolview"
	"github.com/sdougbrown/poo/wire/protocol"
)

func hostlessTheme() (protocol.Theme, error) {
	var paths []string
	if dir, err := configdir.User(); err == nil {
		paths = append(paths, filepath.Join(dir, "theme.json"))
	}
	if dir, ok := configdir.DarwinFallback(); ok {
		paths = append(paths, filepath.Join(dir, "theme.json"))
	}
	return loadTheme(paths...)
}

func loadTheme(paths ...string) (protocol.Theme, error) {
	theme := baseTheme()
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return protocol.Theme{}, fmt.Errorf("reading theme %s: %w", path, err)
		}
		var overrides map[string]json.RawMessage
		if err := json.Unmarshal(data, &overrides); err != nil {
			return protocol.Theme{}, fmt.Errorf("invalid theme %s: %w", path, err)
		}
		if overrides == nil {
			return protocol.Theme{}, fmt.Errorf("invalid theme %s: expected an object of color tokens", path)
		}
		colors := make(map[string]protocol.ThemeToken, len(overrides))
		for _, name := range slices.Sorted(maps.Keys(overrides)) {
			switch name {
			case "tool_marker":
				var marker *string
				if err := json.Unmarshal(overrides[name], &marker); err != nil || marker == nil {
					return protocol.Theme{}, fmt.Errorf("invalid theme %s: tool_marker needs a string", path)
				}
				theme.ToolDisplays = map[string]protocol.ToolDisplay{"": {Marker: sanitize.Line(*marker)}}
				continue
			case "feed_marker":
				var marker *string
				if err := json.Unmarshal(overrides[name], &marker); err != nil || marker == nil {
					return protocol.Theme{}, fmt.Errorf("invalid theme %s: feed_marker needs a string", path)
				}
				clean := sanitize.Line(*marker)
				theme.FeedMarker = &clean
				continue
			case toolview.HeaderBackground, toolview.InputBackground, toolview.OutputBackground, toolview.ErrorBackground:
			default:
				if _, ok := theme.Tokens[name]; !ok {
					return protocol.Theme{}, fmt.Errorf("invalid theme %s: unknown token %q", path, name)
				}
			}
			var color protocol.Color
			err := json.Unmarshal(overrides[name], &color)
			index, indexed := color.Index()
			rgb, hex := color.RGB()
			switch {
			case err == nil && indexed:
				colors[name] = protocol.ThemeToken{Index: &index}
			case err == nil && hex:
				colors[name] = protocol.ThemeToken{RGB: rgb}
			default:
				return protocol.Theme{}, fmt.Errorf("invalid theme %s: token %q needs a 0–255 index or #rrggbb color", path, name)
			}
		}
		theme.Tokens = client.ResolveTheme(colors)
		return theme, nil
	}
	return theme, nil
}

func tokenStyle(tokens map[string]protocol.ThemeToken, name string) lipgloss.Style {
	style := lipgloss.NewStyle()
	if value, ok := tokenColor(tokens, name); ok {
		style = style.Foreground(lipgloss.Color(value))
	}
	return style
}

func (m *model) setTheme(theme protocol.Theme) {
	if len(theme.Tokens) == 0 {
		return
	}
	theme.Tokens = client.ResolveTheme(theme.Tokens)
	m.renderer.setTheme(theme)
	m.editor.setTheme(theme)
	m.welcome.setTheme(theme)
	if m.transcript.setTheme(theme) {
		m.refreshViewport()
	}
}
