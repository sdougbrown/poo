package tui

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

// formRows is the most fields the form draws at once; the window scrolls to
// keep the selection in it.
const formRows = 12

// formOverlay is an open form: the snapshot the host sent, the draft the
// person edits, and what the client's own judge says of the draft.
type formOverlay struct {
	snapshot protocol.FormSnapshot
	// judge judges the draft, nil for a read-only form, which carries no
	// rules and submits nothing.
	judge  *client.FormJudge
	draft  map[string]any
	judged map[string]client.FieldJudgement
	// fair holds the options of each select field that the judge finds
	// fair beside the rest of the draft.
	fair     map[string][]string
	selected int
	// notice is why the last submit did not go through: the client's own
	// judge, or the host's refusal.
	notice string
}

// newFormOverlay opens a form over its snapshot, with the snapshot's values
// as the draft.
func newFormOverlay(snapshot protocol.FormSnapshot) (*formOverlay, error) {
	f := &formOverlay{snapshot: snapshot, draft: maps.Clone(snapshot.Values)}
	if f.draft == nil {
		f.draft = map[string]any{}
	}
	if len(snapshot.Schema) > 0 {
		judge, err := client.NewFormJudge(snapshot)
		if err != nil {
			return nil, err
		}
		f.judge = judge
	}
	return f, f.rejudge()
}

// rejudge judges the draft, and every option each select field could take,
// after every edit. The derived conditions follow the drafted values, so what
// the form offers follows them too, without a round trip.
func (f *formOverlay) rejudge() error {
	if f.judge == nil {
		return nil
	}
	judged, err := f.judge.Judge(f.draft)
	if err != nil {
		return err
	}
	f.judged = judged
	f.fair = map[string][]string{}
	for _, field := range f.snapshot.Fields {
		if field.Kind != "select" {
			continue
		}
		for _, option := range field.Options {
			trial := maps.Clone(f.draft)
			trial[field.Name] = option
			judged, err := f.judge.Judge(trial)
			if err != nil {
				return err
			}
			if judged[field.Name].Fair {
				f.fair[field.Name] = append(f.fair[field.Name], option)
			}
		}
	}
	f.selected = min(f.selected, max(0, len(f.visible())-1))
	return nil
}

// visible are the fields the form draws: every one the judge enables for the
// draft, and all of them on a read-only form. A disabled field is one the
// draft gives no meaning, such as a reasoning level for a model that does not
// control its reasoning.
func (f *formOverlay) visible() []protocol.FormField {
	if f.judge == nil {
		return f.snapshot.Fields
	}
	var out []protocol.FormField
	for _, field := range f.snapshot.Fields {
		if status, ok := f.judged[field.Name]; !ok || status.Enabled {
			out = append(out, field)
		}
	}
	return out
}

// cycle moves the selected field's value through the options fair for the
// draft, when the field is a select.
func (f *formOverlay) cycle(delta int) error {
	fields := f.visible()
	if f.judge == nil || len(fields) == 0 || fields[f.selected].Kind != "select" {
		return nil
	}
	name := fields[f.selected].Name
	options := f.fair[name]
	if len(options) == 0 {
		return nil
	}
	current, _ := f.draft[name].(string)
	at := slices.Index(options, current)
	switch {
	case at >= 0:
		at = step(at, delta, len(options))
	case delta > 0:
		at = 0
	default:
		at = len(options) - 1
	}
	f.draft[name] = options[at]
	return f.rejudge()
}

// submission is what a submit sends — the drafted value of every field the
// form draws — or why the client's judge refuses the draft, so a draft the
// client already knows is unfair never reaches the host. A field the draft
// holds no value for is not sent, and the host reads absence as "unchanged",
// so it is judged like the host judges it: not at all.
func (f *formOverlay) submission() (map[string]any, string) {
	values := map[string]any{}
	for _, field := range f.visible() {
		value, ok := f.draft[field.Name]
		if !ok {
			continue
		}
		if status := f.judged[field.Name]; !status.Fair {
			return nil, field.Label + ": " + status.Reason
		}
		values[field.Name] = value
	}
	return values, ""
}

// lines draws the form: a window of its fields with the options fair for the
// draft beside each select, an unfair value's reason under it, and the last
// refusal.
func (f *formOverlay) lines() []protocol.Line {
	hint := " — ↑↓ picks a field, ←→ changes it, enter submits, esc closes "
	if f.judge == nil {
		hint = " — read-only, esc closes "
	}
	lines := []protocol.Line{overlayHeading(" " + f.snapshot.Form + " form" + hint)}
	fields := f.visible()
	first := max(0, f.selected-formRows+1)
	for i := first; i < len(fields) && i < first+formRows; i++ {
		field := fields[i]
		marker := "   "
		if i == f.selected {
			marker = " ❯ "
		}
		text := marker + field.Label + ": " + formValue(field, f.draft[field.Name])
		if options := f.fair[field.Name]; len(options) > 0 {
			text += "   (" + strings.Join(options, " · ") + ")"
		}
		lines = append(lines, overlayText(text, ""))
		// A field the draft holds no value for is not sent — absence reads
		// as "unchanged" — so no refusal names it either.
		if _, drafted := f.draft[field.Name]; drafted {
			if status, ok := f.judged[field.Name]; ok && !status.Fair {
				lines = append(lines, overlayText("     "+status.Reason, "warn"))
			}
		}
	}
	if f.notice != "" {
		lines = append(lines, overlayText(" "+f.notice, "alert"))
	}
	return lines
}

// formValue is what a field shows for its value: a masked one never shows,
// and a list shows its items.
func formValue(field protocol.FormField, value any) string {
	switch {
	case field.Masked:
		return "••••"
	case value == nil:
		return "—"
	}
	if items, ok := value.([]any); ok {
		parts := make([]string, len(items))
		for i, item := range items {
			parts[i] = fmt.Sprint(item)
		}
		return strings.Join(parts, ", ")
	}
	return fmt.Sprint(value)
}

// openForm opens the form overlay over a form's snapshot, in place of the
// palette that asked for it.
func (m *model) openForm(snapshot protocol.FormSnapshot, err error) {
	if err != nil {
		m.fail("the form could not be opened: " + err.Error())
		return
	}
	form, err := newFormOverlay(snapshot)
	if err != nil {
		m.fail("the form could not be judged: " + err.Error())
		return
	}
	m.palette = paletteOverlay{}
	m.form = form
}

// formKey reads the keys the form's bindings left: the arrows and tab move
// between fields and through a select's options, and enter submits.
func (m *model) formKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	f := m.form
	var err error
	switch msg.Code {
	case tea.KeyUp:
		f.selected = step(f.selected, -1, len(f.visible()))
	case tea.KeyDown, tea.KeyTab:
		f.selected = step(f.selected, 1, len(f.visible()))
	case tea.KeyLeft:
		err = f.cycle(-1)
	case tea.KeyRight:
		err = f.cycle(1)
	case tea.KeyEnter:
		return m.submitForm(), true
	default:
		return nil, false
	}
	if err != nil {
		f.notice = "the form could not be judged: " + err.Error()
	}
	return nil, true
}

// submitForm sends the draft through view/form_submit, when the client's own
// judge finds it fair.
func (m *model) submitForm() tea.Cmd {
	f := m.form
	if f.judge == nil {
		f.notice = "this form is read-only"
		return nil
	}
	values, refusal := f.submission()
	if refusal != "" {
		f.notice = refusal
		return nil
	}
	f.notice = ""
	conn := m.conn
	params := protocol.FormSubmitParams{SessionID: m.sessionID, Form: f.snapshot.Form, Values: values}
	return func() tea.Msg {
		return formSubmitMsg{form: f, err: conn.Call(protocol.MethodViewFormSubmit, params, nil)}
	}
}

// formSubmitted closes the form the host accepted, or shows the host's reason
// on the form it refused. The host judges a submit again, and where its judge
// and the client's disagree, the host's answer stands.
func (m *model) formSubmitted(form *formOverlay, err error) {
	if form != m.form {
		// The form closed while its submit was out: there is nothing to
		// draw the answer on but the transcript.
		if err != nil {
			m.fail(err.Error())
		}
		return
	}
	if err == nil {
		m.form = nil
		return
	}
	var refused *protocol.Error
	if errors.As(err, &refused) {
		form.notice = refused.Message
		return
	}
	form.notice = err.Error()
}
