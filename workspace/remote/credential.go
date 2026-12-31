package remote

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/sdougbrown/poo/workspace/protocol"
)

func infoContainsCredential(info protocol.InfoResponse, credential string) bool {
	if credential == "" {
		return false
	}
	if strings.Contains(info.Root, credential) {
		return true
	}
	for _, tool := range info.Tools {
		if strings.Contains(tool, credential) {
			return true
		}
	}
	return false
}

func resultContainsCredential(result protocol.Result, credential string) bool {
	if credential == "" {
		return false
	}
	if strings.Contains(result.Text, credential) {
		return true
	}
	if structuredContainsCredential(result.Structured, credential) {
		return true
	}
	for _, attachment := range result.Attachments {
		if strings.Contains(attachment.Modality, credential) ||
			strings.Contains(attachment.MediaType, credential) ||
			bytes.Contains(attachment.Data, []byte(credential)) {
			return true
		}
	}
	return false
}

func structuredContainsCredential(raw json.RawMessage, credential string) bool {
	if len(raw) == 0 {
		return false
	}
	if bytes.Contains(raw, []byte(credential)) {
		return true
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	return jsonValueContainsCredential(value, credential)
}

func jsonValueContainsCredential(value any, credential string) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, credential)
	case []any:
		for _, item := range v {
			if jsonValueContainsCredential(item, credential) {
				return true
			}
		}
	case map[string]any:
		for key, item := range v {
			if strings.Contains(key, credential) || jsonValueContainsCredential(item, credential) {
				return true
			}
		}
	}
	return false
}
