package core

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxSessionNameLen is the longest session name, in runes.
const MaxSessionNameLen = 120

// ValidateSessionName checks a session name.
//
// A name is at most MaxSessionNameLen runes of valid UTF-8, with no
// control character and no line or paragraph separator: it is drawn on one
// line of a picker, a log and a footer, and a character that ends the line
// would break every one of them. The name is trimmed, so surrounding space
// is not part of it, and an empty name is allowed: it clears the name.
//
// It returns the name as it is recorded.
func ValidateSessionName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) {
		return "", &ErrInvalidInput{Message: "poo: the session name is not valid UTF-8"}
	}
	if utf8.RuneCountInString(name) > MaxSessionNameLen {
		return "", &ErrInvalidInput{Message: fmt.Sprintf(
			"poo: the session name is longer than %d characters", MaxSessionNameLen)}
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return "", &ErrInvalidInput{Message: fmt.Sprintf(
				"poo: the session name holds the control character %U", r)}
		}
	}
	return name, nil
}

// Name returns the session's name, and the empty string when it has none.
func (s *Session) Name() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.name
}

// SetName records the session's name, and an empty name clears it.
//
// The name is a session-log fact: the call writes a session.named record,
// then publishes the new name in live state, then emits session.renamed.
// A write that fails leaves the session's name as it was, because the
// record is the truth and the memory must not outrun it.
//
// Renaming is allowed while a run is active: the name is not part of the
// model's context, so it does not wait for admission. The close's fence
// still orders it against a close, and a closed or broken session refuses
// it.
func (s *Session) SetName(ctx context.Context, name string) error {
	name, err := ValidateSessionName(name)
	if err != nil {
		return err
	}
	s.nameMu <- struct{}{}
	defer func() { <-s.nameMu }()

	gate, ok := s.beginWrite("session.named")
	if !ok {
		return ErrSessionClosed
	}
	s.mu.Lock()
	closed, broken := s.closed || s.unloading, s.broken
	s.mu.Unlock()
	if closed {
		s.endWrite(gate)
		return ErrSessionClosed
	}
	if broken {
		s.endWrite(gate)
		return ErrSessionBroken
	}
	rec := &SessionNamedRecord{
		RecordMeta: NewRecordMeta("session.named"),
		Name:       name,
		NamedAt:    nowRFC3339(),
	}
	if err := s.writeClaimed(ctx, rec, gate); err != nil {
		return err
	}
	s.mu.Lock()
	// The close may have fenced the write between the check above and the
	// append: a fenced write is abandoned and reported as success, so the
	// name is published only while the session still takes it.
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	if s.broken {
		s.mu.Unlock()
		return ErrSessionBroken
	}
	s.name = name
	tx := s.liveTxLocked()
	tx.stage(func(state *LiveState) { state.Session.Name = name })
	tx.commitLocked()
	s.mu.Unlock()
	s.events.emit(EventSessionRenamed, map[string]any{"name": name})
	return nil
}
