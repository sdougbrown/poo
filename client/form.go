package client

import (
	"encoding/json"
	"fmt"

	umpire "github.com/umpire-tools/umpire-go"

	"github.com/sdougbrown/poo/wire/protocol"
)

// FormJudge judges a form's draft the way the host judges its submit: the
// snapshot's schema, its fixed conditions, and each derived condition looked
// up for the draft's value of the field it follows. A client judges every
// edit with it, so what a form offers follows the drafted values without a
// round trip; the host judges the submit again, and its answer is the one
// that routes.
type FormJudge struct {
	engine     *umpire.Umpire
	conditions map[string]any
	derived    map[string]protocol.DerivedCondition
}

// FieldJudgement is what the judge says of one field of a draft.
type FieldJudgement struct {
	// Enabled says the field applies to the draft. A form hides a field
	// that does not.
	Enabled bool
	// Fair says the rules accept the field's value.
	Fair bool
	// Reason says why the field is disabled or its value unfair.
	Reason string
}

// NewFormJudge builds the judge for a form's snapshot. A snapshot without a
// schema is a read-only form, which has nothing to judge.
func NewFormJudge(snapshot protocol.FormSnapshot) (*FormJudge, error) {
	parsed, err := umpire.ParseSchema(snapshot.Schema)
	if err != nil {
		return nil, fmt.Errorf("the %s form's schema does not parse: %w", snapshot.Form, err)
	}
	engine, err := umpire.NewFromSchema(parsed)
	if err != nil {
		return nil, fmt.Errorf("the %s form's schema does not build: %w", snapshot.Form, err)
	}
	// The conditions are read as the wire carries them: a host's lists
	// arrive as JSON arrays, so a snapshot judges the same whether it
	// crossed a wire or not.
	var wire struct {
		Conditions map[string]any                       `json:"conditions"`
		Derived    map[string]protocol.DerivedCondition `json:"derived"`
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return nil, fmt.Errorf("the %s form's conditions do not encode: %w", snapshot.Form, err)
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		return nil, fmt.Errorf("the %s form's conditions do not decode: %w", snapshot.Form, err)
	}
	return &FormJudge{engine: engine, conditions: wire.Conditions, derived: wire.Derived}, nil
}

// Judge judges a draft, field by field.
func (j *FormJudge) Judge(draft map[string]any) (map[string]FieldJudgement, error) {
	conditions := make(map[string]any, len(j.conditions)+len(j.derived))
	for name, value := range j.conditions {
		conditions[name] = value
	}
	for name, derived := range j.derived {
		key, _ := draft[derived.From].(string)
		conditions[name] = derived.Table[key]
	}
	checked, err := j.engine.Check(draft, conditions, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[string]FieldJudgement, len(checked))
	for name, field := range checked {
		out[name] = FieldJudgement{Enabled: field.Enabled, Fair: field.Fair, Reason: field.Reason}
	}
	return out, nil
}
