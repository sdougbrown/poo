package config

import (
	"encoding/json"
	"fmt"
)

// DisplaySettings reads a settings document as a form shows it: one value per
// leaf the settings schema declares, read through the fields the settings
// check reads, and the facts the schema's conditions name.
//
// The document is the effective settings settings/get answers, with the
// credentials already redacted. A leaf the settings do not hold has no value,
// exactly as the check reads it — an empty string, an absent pointer and an
// empty list are unset — and a list stays a list. The objects the check
// judges by hand (the models, the endpoints, the permission rules) are not
// leaves of the schema, so none of them reaches the values.
//
// The values are not masked: free text — a prompt, a path — is the caller's to
// hide before it leaves the process. has_wire_client is the runtime's fact,
// not the document's, so it reads false here and a caller that knows its
// runtime supplies it.
func DisplaySettings(document []byte) (values, conditions map[string]any, err error) {
	var settings Settings
	if err := json.Unmarshal(document, &settings); err != nil {
		return nil, nil, fmt.Errorf("config: the settings document does not decode: %w", err)
	}
	settings.Permission.askersNamed = namesAskers(document)
	if values, err = jsonObject(fieldsOf(&settings)); err != nil {
		return nil, nil, err
	}
	if conditions, err = jsonObject(conditionsOf(&settings)); err != nil {
		return nil, nil, err
	}
	return values, conditions, nil
}

// jsonObject re-reads a generated struct as the JSON object its tags name, so
// the keys are the schema's own.
func jsonObject(v any) (map[string]any, error) {
	encoded, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("config: encoding the display: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil, fmt.Errorf("config: decoding the display: %w", err)
	}
	return out, nil
}
