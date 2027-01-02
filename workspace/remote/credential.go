package remote

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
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

func resultContainsCredential(result protocol.Result, credential string) (bool, error) {
	if credential == "" {
		return false, nil
	}
	if strings.Contains(result.Text, credential) {
		return true, nil
	}
	structured, err := structuredContainsCredential(result.Structured, credential)
	if err != nil || structured {
		return structured, err
	}
	for _, attachment := range result.Attachments {
		if strings.Contains(attachment.Modality, credential) ||
			strings.Contains(attachment.MediaType, credential) ||
			bytes.Contains(attachment.Data, []byte(credential)) {
			return true, nil
		}
	}
	return false, nil
}

func structuredContainsCredential(raw json.RawMessage, credential string) (bool, error) {
	if len(raw) == 0 {
		return false, nil
	}
	if bytes.Contains(raw, []byte(credential)) {
		return true, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	for {
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if text, ok := token.(string); ok && strings.Contains(text, credential) {
			return true, nil
		}
	}
}
