package tui

import (
	"maps"
	"strings"

	"github.com/charmbracelet/glamour"
	gansi "github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// markdownRenderer renders replies for the transcript.
//
// The style is glamour's dark one, the repl's on a dark terminal, painted in
// the colors the theme names. The renderer is built once per width and
// theme: a resize or a new theme rebuilds it, a frame does not.
type markdownRenderer struct {
	// tokens are the theme the style was painted from, nil until the first
	// render paints the base theme.
	tokens map[string]protocol.ThemeToken
	// tr is the renderer, built at width; nil until a render needs it.
	tr    *glamour.TermRenderer
	width int
	// render renders one sanitized source at a width. Nil renders through
	// glamour; a test puts a failing renderer in.
	render func(source string, width int) (string, error)
}

// setTheme paints the style in a theme's colors, and reports whether that
// changed it. An empty theme keeps the colors there are, as the slot
// renderer's does.
func (md *markdownRenderer) setTheme(theme protocol.Theme) bool {
	if len(theme.Tokens) == 0 || maps.EqualFunc(md.tokens, theme.Tokens, sameToken) {
		return false
	}
	md.tokens, md.tr = theme.Tokens, nil
	return true
}

// sameToken reports whether two theme tokens paint the same color.
func sameToken(a, b protocol.ThemeToken) bool {
	if (a.Index == nil) != (b.Index == nil) || a.Index != nil && *a.Index != *b.Index {
		return false
	}
	return a.RGB == b.RGB
}

// lines renders an untrusted markdown source at a width, and reports false
// when the renderer refused it. The rows carry only the styling the render
// painted, and the blank rows glamour puts around a document go: the
// transcript separates its blocks itself.
func (md *markdownRenderer) lines(source string, width int) ([]string, bool) {
	source = sanitize.Markdown(source)
	if strings.TrimSpace(source) == "" {
		return nil, true
	}
	render := md.render
	if render == nil {
		render = md.glamour
	}
	out, err := render(source, width)
	if err != nil {
		return nil, false
	}
	rows := strings.Split(sanitize.Rendered(out), "\n")
	for len(rows) > 0 && blankRow(rows[0]) {
		rows = rows[1:]
	}
	for len(rows) > 0 && blankRow(rows[len(rows)-1]) {
		rows = rows[:len(rows)-1]
	}
	return rows, true
}

// blankRow reports whether a rendered row shows nothing but space.
func blankRow(row string) bool {
	return strings.TrimSpace(ansi.Strip(row)) == ""
}

// glamour renders a source with the renderer built for the width and theme.
func (md *markdownRenderer) glamour(source string, width int) (string, error) {
	if md.tr == nil || md.width != width {
		if md.tokens == nil {
			md.tokens = baseTheme().Tokens
		}
		// The 256-color palette is the floor the interface draws to:
		// glamour bakes its SGR strings in it, and the terminal that has
		// fewer paints what it can of the same picture.
		tr, err := glamour.NewTermRenderer(
			glamour.WithStyles(themedStyle(md.tokens)),
			glamour.WithWordWrap(width),
			glamour.WithColorProfile(termenv.ANSI256),
		)
		if err != nil {
			return "", err
		}
		md.tr, md.width = tr, width
	}
	return md.tr.Render(source)
}

// themedStyle is glamour's dark style with the theme's colors where the
// theme names one: the text, the headings, code and links.
func themedStyle(tokens map[string]protocol.ThemeToken) gansi.StyleConfig {
	style := styles.DarkStyleConfig
	paint := func(target **string, token string) {
		if color, ok := tokenColor(tokens, token); ok {
			*target = &color
		}
	}
	paint(&style.Document.Color, "fg")
	paint(&style.Heading.Color, "markdown_heading")
	paint(&style.H1.Color, "markdown_title")
	paint(&style.H1.BackgroundColor, "markdown_title_bg")
	paint(&style.Code.BackgroundColor, "markdown_code_bg")
	paint(&style.CodeBlock.Color, "markdown_code_block")
	paint(&style.HorizontalRule.Color, "markdown_rule")
	paint(&style.Link.Color, "markdown_link")
	paint(&style.LinkText.Color, "markdown_link_text")
	return style
}

// tokenColor is a theme token's color the way glamour reads one: the palette
// index when the token has one, its RGB otherwise. The slot renderer reads
// the same precedence through this helper, so the two renderers cannot paint
// a token differently.
func tokenColor(tokens map[string]protocol.ThemeToken, name string) (string, bool) {
	token, ok := tokens[name]
	switch {
	case !ok:
		return "", false
	case token.Index != nil:
		return indexString(*token.Index), true
	case token.RGB != "":
		return token.RGB, true
	}
	return "", false
}
