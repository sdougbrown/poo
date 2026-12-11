// Package feedrecord holds the record a feed's producer and a command
// filter exchange: the message envelope both read and write, and the rule
// both apply to the object a record carries beside its text.
//
// A feed's command writes one record per line, and a command filter reads
// one and writes any number back. Both ends of that pipe are one shape, so
// the shape and the rule live here rather than in either side, and a rule
// that changes reaches the producer and the filter together.
package feedrecord

import (
	"bytes"
	"encoding/json"
	"errors"
)

// Image is the image a record names, by its path.
type Image struct {
	// Path is the image's file. A relative path answers to the
	// directory the record's command runs in.
	Path string `json:"path"`
	// MediaType is the image's media type, as the record declares it.
	// It is empty when the record names none, and the session's own
	// read must agree with it when it is not.
	MediaType string `json:"media,omitempty"`
}

// Record is one record: a message a feed's command wrote, or the one a
// command filter wrote back.
type Record struct {
	// Text is the message's text. It is required, unless the record
	// names an image.
	Text string `json:"text"`
	// From names the sender, and is empty when the record names none.
	From string `json:"from"`
	// Image is the image the record names, and nil when it names none.
	Image *Image `json:"image,omitempty"`
	// Data is the object the record carries beside its text, and nil
	// when it carries none.
	Data json.RawMessage `json:"data,omitempty"`
}

// The refusals a record's shape takes, so a caller can name its own
// subject and still match the rule.
var (
	// ErrNoText reports a record that has neither text nor an image.
	ErrNoText = errors.New("has no text")
	// ErrImageNoPath reports a record that names an image with no path.
	ErrImageNoPath = errors.New("names an image with no path")
	// ErrDataNotObject reports data that is not a JSON object.
	ErrDataNotObject = errors.New("has a data that is not an object")
)

// Validate checks the record's shape and returns its data, normalized.
//
// The returned data is the record's object, or nil when the record
// carries none. The errors wrap one of the package's refusals, so a
// caller reports its own subject without restating the rule.
func (r Record) Validate() (json.RawMessage, error) {
	if r.Text == "" && r.Image == nil {
		return nil, ErrNoText
	}
	if r.Image != nil && r.Image.Path == "" {
		return nil, ErrImageNoPath
	}
	return NormalizeData(r.Data)
}

// NormalizeData returns the object a record's data names, or nil for one
// that carries none.
//
// Absent data and a null are both no data: a filter that forwards a
// `{text, from, data}` picks up a null where the source named none, and a
// null is the absence of data rather than a record to refuse. Any other
// value that is not a JSON object is refused: the data is the channel a
// consumer reads as an object, and a scalar there is a producer whose
// record the session cannot read.
func NormalizeData(data json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if !IsObject(trimmed) {
		return nil, ErrDataNotObject
	}
	return trimmed, nil
}

// IsObject reports whether raw is one JSON object and nothing else.
func IsObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 1 && trimmed[0] == '{' && json.Valid(trimmed)
}
