package feed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/sdougbrown/poo/internal/feedrecord"
	"github.com/sdougbrown/poo/internal/scopeschema"
	"github.com/sdougbrown/poo/safety/exec"
)

// The limits one attempt reads under.
const (
	// MaxLineBytes is the longest line a feed's stdout may carry, and
	// the longest record a filter may write. A line is one message, so
	// a longer one is a feed or a filter printing something that is not
	// a message: the attempt fails rather than the session holding it
	// in memory. A filter run writes a stream of records, each this
	// long at most, under a total cap its caller sets.
	MaxLineBytes = 1 << 20
	// maxStderrBytes is how much of a command's stderr one attempt
	// logs. A feed that floods its diagnostics loses the rest: the log
	// is not the feed's output.
	maxStderrBytes = 64 << 10
	// MaxStateValueBytes is the maximum encoded byte size of a state
	// feed's "data" JSON value, derived from the shared live-state limit.
	// A larger value fails the attempt.
	MaxStateValueBytes = scopeschema.MaxStateValueBytes
)

// silentLogger drops what a runner that was given no logger says.
var silentLogger = slog.New(slog.DiscardHandler)

// Sentinels the runner wraps around its attempt failures so a caller can
// classify why an attempt ended without matching message text.
var (
	// ErrCommandFailed reports the command exited nonzero.
	ErrCommandFailed = errors.New("the feed command exited nonzero")
	// ErrMalformedOutput reports stdout did not follow the feed protocol.
	ErrMalformedOutput = errors.New("the feed command wrote malformed output")
	// ErrStartFailed reports the command could not be started.
	ErrStartFailed = errors.New("the feed command could not start")
	// ErrEmitRefused reports the session refused an input the command
	// emitted, which is the session's refusal and not malformed output.
	ErrEmitRefused = errors.New("the feed input was refused")
)

// Run is one attempt of a feed's process.
//
// dir is the directory the command runs in, and session resolves the
// manifest's scoped references: `session:id` resolves to the ID of the
// session the feed runs beside, and `scope:NAME` to the value the
// subscription named. Both are the session's to hand over: a feed follows
// the session it runs beside rather than the directory the binary was
// built in, and its scoped references resolve beside that session.
type Run func(ctx context.Context, dir string, session func(scope, name string) (string, error), emit func(from, text string, image *Image) error, log *slog.Logger) error

// RunWithData is one attempt of a feed's process, with the record's data.
//
// It is Run with the object the record carried beside its text handed to
// the session as well. A feed whose record names no data passes nil, and
// a consumer that keeps the data is what a feed's filter sees.
type RunWithData func(ctx context.Context, dir string, session func(scope, name string) (string, error), emit func(from, text string, image *Image, data json.RawMessage) error, log *slog.Logger) error

// Image is the image a feed's message names, by its path.
//
// The runner does not read the file: it enforces the envelope's shape
// alone, and the session reads the bytes when the input is accepted, so
// an image that does not read fails the attempt the way a refused
// input does.
//
// The shape is the record's own — one image struct for the producer, the
// filter and the session — and the alias keeps the package's name for the
// consumers that write `*feed.Image`.
type Image = feedrecord.Image

// StateRun is one attempt of a state feed's process.
type StateRun func(ctx context.Context, dir string, session func(scope, name string) (string, error), emit func(data json.RawMessage) error, log *slog.Logger) error

// Runner returns the run that runs one attempt of a feed's command.
//
// Each call starts the manifest's command once in the directory it is
// given, with the environment the manifest declares, hands its stdout to
// the session line by line, and reaps the process before it returns, so
// nothing the attempt started outlives it.
//
// A line is one JSON object naming the message the feed wants
// delivered:
//
//	{"text": "the message", "from": "alice"}
//
// A message may name an image beside its text:
//
//	{"text": "the look", "image": {"path": "shot.png", "media": "image/png"}}
//
// `text` is required and is not empty, unless the message names an
// image. `from` names the sender and may be left out.
//
// A message that names an image may leave its text empty. The image is
// the message, and the image's path is required. A blank line is
// skipped, and a field the message does not name is
// ignored, so a feed may carry its own bookkeeping in a line. A line
// the object does not describe is a protocol failure: silence about a
// message is better than a guess at what it meant.
//
// The first protocol failure — a line that is not such an object, a
// line longer than the line limit, or an input the session refuses — is
// the attempt's error. The runner then stops the command, discards
// whatever else it says, and still reaps it.
//
// The command's stderr is the runner's diagnostics: it goes to the
// attempt's log, never to the model, and never into an input.
//
// The environment follows a registered tool's rules: the benign names,
// then the manifest's own entries, resolved through env. An `env:NAME`
// reference resolves against the session's scrubbed environment, and a
// scoped reference — `session:id` or `scope:NAME` — resolves through the
// resolver the caller hands over. A reference that does not resolve fails
// the attempt, and the command does not start.
func Runner(spec Spec, ex exec.Executor, env func(string) (string, bool)) Run {
	withData := RunnerWithData(spec, ex, env)
	return func(ctx context.Context, dir string, session func(scope, name string) (string, error), emit func(from, text string, image *Image) error, log *slog.Logger) error {
		// The old seam has nowhere to put a record's data, so it is
		// dropped here: a consumer that wires this adapter keeps the
		// messages it always did, and one that wants the data calls
		// RunnerWithData.
		return withData(ctx, dir, session, func(from, text string, image *Image, _ json.RawMessage) error {
			return emit(from, text, image)
		}, log)
	}
}

// RunnerWithData returns the run that runs one attempt of a feed's command
// and hands the session the object each record carries.
//
// It is Runner with the record's `data` on the emit:
//
//	{"text": "the message", "from": "alice", "data": {"kind": "note"}}
//
// The data is the object the record carried, or nil when it named none,
// and a `null` is none. A data that is not a JSON object is a protocol
// failure, the way a line that is not a record is: the attempt fails and
// the command is stopped.
func RunnerWithData(spec Spec, ex exec.Executor, env func(string) (string, bool)) RunWithData {
	return func(ctx context.Context, dir string, session func(scope, name string) (string, error), emit func(from, text string, image *Image, data json.RawMessage) error, log *slog.Logger) error {
		return runAttempt(ctx, spec, ex, env, dir, session, log, func(cancel context.CancelFunc) *lineReader {
			return &lineReader{emit: emit, cancel: cancel}
		})
	}
}

// RunnerWithEnv runs one attempt of a command with a prepared argv,
// environment and stdin, streaming its stdout through the feed record
// protocol.
//
// It is RunnerWithData for a command the session built itself, such as an
// ad-hoc subscribe command: the argv carries its own shell and arguments,
// env is the child environment already scrubbed, and input is the text
// written to the command's stdin, or nil for the null device.
func RunnerWithEnv(argv []string, env []string, input *string, ex exec.Executor) RunWithData {
	return func(ctx context.Context, dir string, _ func(scope, name string) (string, error), emit func(from, text string, image *Image, data json.RawMessage) error, log *slog.Logger) error {
		spec := Spec{Name: "ad-hoc", Command: argv}
		return runAttemptWithEnv(ctx, spec, ex, env, input, dir, log, func(cancel context.CancelFunc) *lineReader {
			return &lineReader{emit: emit, cancel: cancel}
		})
	}
}

// StateRunner returns the run that runs one attempt of a state feed's command.
//
// Each non-blank line on stdout is one JSON object of the form {"data": <JSON>}.
// Missing "data", the presence of "text" or "image", invalid JSON, invalid
// UTF-8, or a value over MaxStateValueBytes fails the attempt and stops the
// command. data: null is valid.
func StateRunner(spec Spec, ex exec.Executor, env func(string) (string, bool)) StateRun {
	return func(ctx context.Context, dir string, session func(scope, name string) (string, error), emit func(data json.RawMessage) error, log *slog.Logger) error {
		return runAttempt(ctx, spec, ex, env, dir, session, log, func(cancel context.CancelFunc) *lineReader {
			return &lineReader{emitState: emit, stateMode: true, cancel: cancel}
		})
	}
}

// runAttempt starts the spec's command, streams stdout through the configured
// lineReader, logs stderr, and reaps the child before returning.
func runAttempt(ctx context.Context, spec Spec, ex exec.Executor, env func(string) (string, bool), dir string, session func(scope, name string) (string, error), log *slog.Logger, newReader func(context.CancelFunc) *lineReader) error {
	resolved, err := spec.ResolveEnvScoped(env, session)
	if err != nil {
		return fmt.Errorf("feed %q: %w", spec.Name, err)
	}
	if resolved == nil {
		// A nil environment means "the executor's own" to the
		// executors, and a feed is the session's command, not the
		// host's: an empty one says the manifest declared nothing.
		resolved = []string{}
	}
	return runAttemptWithEnv(ctx, spec, ex, resolved, nil, dir, log, newReader)
}

// runAttemptWithEnv starts the spec's command with an already resolved
// environment and stdin, streams stdout, logs stderr, and reaps the child.
func runAttemptWithEnv(ctx context.Context, spec Spec, ex exec.Executor, resolved []string, input *string, dir string, log *slog.Logger, newReader func(context.CancelFunc) *lineReader) error {
	// The runner cancels its own context as well as the session's:
	// a protocol failure has to stop the command, and the executor
	// stops it when the context ends.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdout := newReader(cancel)
	stderr := newStderrLog(log, maxStderrBytes)
	proc, err := ex.Start(runCtx, exec.Command{
		Argv:   spec.Command,
		Dir:    dir,
		Env:    resolved,
		Stdin:  input,
		Stderr: stderr,
	}, stdout)
	if err != nil {
		return fmt.Errorf("feed %q: %w: %w", spec.Name, ErrStartFailed, err)
	}
	// The output is read to its end before Wait returns, so every
	// line is in by now and the last one is decoded here.
	code, _ := proc.Wait()
	stderr.finish()
	if ctx.Err() != nil {
		// The attempt was stopped, so a line the command left
		// unterminated is not a message: the session is not taking
		// input for the attempt any more.
		if err := stdout.failure(); err != nil {
			return err
		}
		return ctx.Err()
	}
	if err := stdout.finish(); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("feed %q: the command exited with status %d: %w", spec.Name, code, ErrCommandFailed)
	}
	return nil
}

// message is one line of a feed's stdout: the input the feed emits.
//
// The record's shape is the one a command filter reads and writes, so both
// ends of the pipe accept the same envelope. The runner's own message type
// is an alias for it, and the JSON tags live there.
type message = feedrecord.Record

// lineReader turns a command's stdout into the inputs the feed emits.
//
// The executor writes the output as it arrives and does not stop when
// the writer refuses it, so a failure is recorded rather than returned:
// every later byte is discarded, and the attempt's error is what was
// recorded first. A writer that returned its error would be a writer
// the executor keeps writing to, and the command behind a full pipe
// would never end.
type lineReader struct {
	// emit queues one message input, with the object the record carries.
	// It is the session's, and its refusal ends the attempt.
	emit func(from, text string, image *Image, data json.RawMessage) error
	// emitState delivers one state value when stateMode is true.
	emitState func(data json.RawMessage) error
	// stateMode switches the line grammar from messages to {"data": <JSON>}.
	stateMode bool
	// cancel stops the command.
	cancel context.CancelFunc
	// pending holds the bytes of the line that has not ended yet.
	pending []byte
	// err is the first failure, and nil while the lines are good.
	err error
}

// Write reads the output the executor hands over, one line at a time.
//
// The write always reports every byte as taken, whatever the lines say:
// the executor has no way to stop a command that keeps writing, so
// discarding is how the attempt keeps its output from blocking the
// process.
func (r *lineReader) Write(p []byte) (int, error) {
	n := len(p)
	if r.err != nil {
		return n, nil
	}
	r.pending = append(r.pending, p...)
	for {
		end := bytes.IndexByte(r.pending, '\n')
		if end < 0 {
			break
		}
		line := string(r.pending[:end])
		r.pending = r.pending[end+1:]
		if err := r.accept(line); err != nil {
			return n, nil
		}
	}
	if len(r.pending) > MaxLineBytes {
		r.fail(fmt.Errorf("a line is longer than %d bytes", MaxLineBytes))
	}
	return n, nil
}

// finish decodes the line the command left unterminated and returns the
// attempt's first failure.
func (r *lineReader) finish() error {
	if r.err != nil {
		return r.err
	}
	if len(r.pending) == 0 {
		return nil
	}
	line := string(r.pending)
	r.pending = nil
	_ = r.accept(line)
	return r.err
}

// failure returns the attempt's first failure.
func (r *lineReader) failure() error {
	return r.err
}

// accept decodes one line and emits the input it names.
//
// A blank line is skipped: a feed that separates its messages with one
// is still describing itself, not sending an empty message. A line past
// the limit is the attempt's failure before anything decodes it, so a
// complete line is held to the same limit as one still arriving.
func (r *lineReader) accept(line string) error {
	if len(line) > MaxLineBytes {
		return r.fail(fmt.Errorf("a line is longer than %d bytes", MaxLineBytes))
	}
	if strings.TrimSpace(line) == "" {
		return nil
	}
	if r.stateMode {
		return r.acceptState(line)
	}
	var msg message
	// A line holds one object and nothing else: a second value, or
	// anything after the first, is a feed whose output the session
	// cannot read, and following the first object would deliver
	// something other than what the feed wrote.
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return r.fail(fmt.Errorf("a line is not a feed message: %w", err))
	}
	data, err := msg.Validate()
	if err != nil {
		return r.fail(fmt.Errorf("a feed message %w", err))
	}
	if err := r.emit(msg.From, msg.Text, msg.Image, data); err != nil {
		return r.fail(fmt.Errorf("%w: %w", ErrEmitRefused, err))
	}
	return nil
}

// acceptState decodes one state feed line {"data": <JSON>} and delivers the
// raw JSON value.
func (r *lineReader) acceptState(line string) error {
	if !utf8.ValidString(line) {
		return r.fail(fmt.Errorf("a state feed line is not valid UTF-8"))
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &obj); err != nil || obj == nil {
		if err != nil {
			return r.fail(fmt.Errorf("a line is not a state feed object: %w", err))
		}
		return r.fail(fmt.Errorf("a line is not a state feed object"))
	}
	if _, hasText := obj["text"]; hasText {
		return r.fail(fmt.Errorf("a state feed line must not carry \"text\""))
	}
	if _, hasImage := obj["image"]; hasImage {
		return r.fail(fmt.Errorf("a state feed line must not carry \"image\""))
	}
	data, ok := obj["data"]
	if !ok {
		return r.fail(fmt.Errorf("a state feed line has no \"data\""))
	}
	if len(data) > MaxStateValueBytes {
		return r.fail(fmt.Errorf("a state feed value is %d bytes, over the %d byte limit", len(data), MaxStateValueBytes))
	}
	if err := r.emitState(data); err != nil {
		return r.fail(fmt.Errorf("%w: %w", ErrEmitRefused, err))
	}
	return nil
}

// fail records the attempt's failure and stops the command.
//
// The first failure is the attempt's: what the command says after it is
// the noise of a process on its way out.
func (r *lineReader) fail(err error) error {
	if r.err != nil {
		return r.err
	}
	if !errors.Is(err, ErrEmitRefused) {
		err = fmt.Errorf("%w: %w", ErrMalformedOutput, err)
	}
	r.err = err
	r.pending = nil
	r.cancel()
	return err
}

// stderrLog writes a command's stderr to the attempt's log, a line at a
// time.
//
// The budget bounds one attempt: a feed whose diagnostics run past it
// loses the rest, with one line saying so. A nil logger drops the
// output.
type stderrLog struct {
	// log receives the lines.
	log *slog.Logger
	// left is how many bytes of this attempt's stderr may still be
	// logged.
	left int
	// dropped reports that the budget is spent.
	dropped bool
	// pending holds the bytes of the line that has not ended yet.
	pending []byte
}

// newStderrLog returns the writer for one attempt's stderr.
func newStderrLog(log *slog.Logger, budget int) *stderrLog {
	if log == nil {
		log = silentLogger
	}
	return &stderrLog{log: log, left: budget}
}

// Write logs the output the executor hands over, one line at a time.
//
// It never fails: the log is not the process's to stop, and an
// attempt's failure is the feed's own, not its diagnostics'.
func (w *stderrLog) Write(p []byte) (int, error) {
	n := len(p)
	if w.dropped || w.left <= 0 {
		w.drop()
		return n, nil
	}
	w.pending = append(w.pending, p...)
	for {
		end := bytes.IndexByte(w.pending, '\n')
		if end < 0 {
			break
		}
		line := string(w.pending[:end])
		w.pending = w.pending[end+1:]
		w.line(line)
		if w.dropped {
			return n, nil
		}
	}
	// A line that outgrows what the attempt may log is logged in part:
	// waiting for its end would keep the rest of the output in memory
	// for a command that may never end it.
	if len(w.pending) > w.left {
		w.line(string(w.pending))
		w.pending = nil
	}
	return n, nil
}

// finish logs the line the command left unterminated, if any, and
// returns.
func (w *stderrLog) finish() {
	if w.dropped || len(w.pending) == 0 {
		return
	}
	line := string(w.pending)
	w.pending = nil
	w.line(line)
}

// line logs one line, within the attempt's budget.
//
// A line the budget cannot hold is logged in part, and the rest of the
// attempt's stderr is dropped.
func (w *stderrLog) line(line string) {
	if w.dropped {
		return
	}
	line = strings.TrimRight(line, "\r")
	if line == "" {
		return
	}
	if len(line) > w.left {
		if w.left > 0 {
			w.log.Info("feed stderr", slog.String("line", line[:w.left]))
		}
		w.drop()
		return
	}
	w.left -= len(line) + 1
	w.log.Info("feed stderr", slog.String("line", line))
}

// drop says once that the attempt's stderr is past its budget, and
// stops logging it.
func (w *stderrLog) drop() {
	if w.dropped {
		return
	}
	w.dropped = true
	w.pending = nil
	w.log.Warn("feed stderr dropped: the attempt's stderr is past its limit")
}
