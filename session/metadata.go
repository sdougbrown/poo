package session

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// MetadataOf returns the metadata of a recorded session.
//
// The metadata is the session's header: the first line of its log. The
// header is read without the authority, so a caller may learn what a
// session was before it takes the lock on it.
//
// A session the directory holds no log for is the store's not-found
// failure, and a log in a format this build does not know is the
// codec's mismatch.
func MetadataOf(dir, id string) (Metadata, error) {
	return metadataWith(NewCodec(), dir, id)
}

// metadataWith returns a session's header, read with codec.
func metadataWith(codec Codec, dir, id string) (Metadata, error) {
	if err := ValidateID(id); err != nil {
		return Metadata{}, err
	}
	path := filepath.Join(dir, id+".jsonl")
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Metadata{}, ErrSessionNotFound
		}
		return Metadata{}, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	defer f.Close()
	header, err := readLine(bufio.NewReader(f))
	if err != nil {
		return Metadata{}, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	if header == nil {
		return Metadata{}, &Error{Code: CodeCorruptLog, Message: "the log holds no session"}
	}
	format, err := logFormat(header)
	if err != nil {
		return Metadata{}, err
	}
	if format == codec.Version() {
		return metadataOf(header)
	}
	// A migration takes the whole log, so a log in another format is read
	// to its end.
	data, err := os.ReadFile(path)
	if err != nil {
		return Metadata{}, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	migrated, err := migratedLines(codec, bytesLines(data))
	if err != nil {
		return Metadata{}, err
	}
	return metadataOf(migrated[0])
}

// migratedLines returns a log's lines in the codec's format.
//
// The log's first line names its format, and a log in another format is
// migrated before it is read. Every read of a log's lines goes through it, so
// the format's knowledge stays in one place. A new format's migration then
// reaches a load, a header read and a fork alike.
func migratedLines(codec Codec, lines [][]byte) ([][]byte, error) {
	format, err := logFormat(lines[0])
	if err != nil {
		return nil, err
	}
	if format == codec.Version() {
		return lines, nil
	}
	migrated, err := codec.Migrate(format, lines)
	if err != nil {
		return nil, err
	}
	return migrated, nil
}

// ValidateID checks a session id before it is joined to a path.
//
// An id is a plain file name: it may not carry a path separator or
// name a parent directory, so a client cannot make the store read or
// write outside its directory.
func ValidateID(id string) error {
	if id == "" || id == "." || id == ".." {
		return ErrInvalidSessionID
	}
	if strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return ErrInvalidSessionID
	}
	return nil
}
