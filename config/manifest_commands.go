package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// commandManifests are the manifests the settings' commands wrote: the files
// a manifest load reads beside the paths, and the label each one is named by
// in a failure.
//
// The manifests a command prints are files for the length of one load: the
// loaders take file paths, so a command's standard output is written to a
// file of the build's own and handed to the same load the paths feed. The
// directory is removed as soon as the load returns.
type commandManifests struct {
	// dir is the directory the files live in, and empty when no command ran.
	dir string
	// files are the manifest files, in the order the commands were named.
	files []string
	// labels name each file by the command that wrote it, e.g.
	// "command: avenor manifest cli-registry".
	labels map[string]string
}

// runManifestCommands runs each command and writes its standard output to a
// manifest file, in the order the commands are named.
//
// The run is synchronous and unbounded: a command is a manifest source the
// operator named, and a source that stalls stalls the build. Standard input
// is not connected, so a command that reads it fails instead of hanging. The
// host environment is inherited as it is, the way the build's other commands
// inherit it, and nothing is expanded here: a manifest's own references
// resolve when the session runs, not when the manifest is loaded.
//
// key is the settings block the commands came from: it names the files, so a
// directory left behind by a failed build says what wrote it.
func runManifestCommands(key string, commands [][]string) (*commandManifests, error) {
	out := &commandManifests{labels: map[string]string{}}
	if len(commands) == 0 {
		return out, nil
	}
	dir, err := os.MkdirTemp("", "poo-manifest-"+key+"-")
	if err != nil {
		return nil, fmt.Errorf("making a directory for the %s manifests: %w", key, err)
	}
	out.dir = dir
	for i, argv := range commands {
		data, err := runManifestCommand(argv)
		if err != nil {
			out.Close()
			return nil, err
		}
		// A command prints one manifest, and JSON is the format its output
		// is read as: the file's extension is what the loaders detect.
		path := filepath.Join(dir, fmt.Sprintf("%d.json", i+1))
		if err := os.WriteFile(path, data, 0o600); err != nil {
			out.Close()
			return nil, fmt.Errorf("%s: writing its manifest: %w", commandLabel(argv), err)
		}
		out.files = append(out.files, path)
		out.labels[path] = commandLabel(argv)
	}
	return out, nil
}

// runManifestCommand runs one command and returns its standard output.
//
// A command that exits non-zero fails with its own stderr, so the operator
// reads the command's own account of what went wrong instead of a decode
// failure about nothing.
func runManifestCommand(argv []string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("a manifest command has no argv")
	}
	label := commandLabel(argv)
	cmd := exec.CommandContext(context.Background(), argv[0], argv[1:]...)
	cmd.Stdin = nil
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, commandFailure(label, err, stderr.Bytes())
	}
	return stdout.Bytes(), nil
}

// commandLabel names a command the way a failure names it: its argv, with the
// settings' own word in front so a manifest that names a path is told from one
// a command printed.
func commandLabel(argv []string) string {
	return "command: " + strings.Join(argv, " ")
}

// commandFailure describes a command that did not produce its manifest.
//
// The command's stderr is the explanation when it wrote one, and the exit
// status is the explanation when it did not: a command that fails without a
// word still has to be told apart from one that fails with a report.
func commandFailure(label string, err error, stderr []byte) error {
	report := strings.TrimSpace(string(stderr))
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if report != "" {
			return fmt.Errorf("%s exited %d: %s", label, exit.ExitCode(), report)
		}
		return fmt.Errorf("%s exited %d", label, exit.ExitCode())
	}
	if report != "" {
		return fmt.Errorf("%s could not run: %w: %s", label, err, report)
	}
	return fmt.Errorf("%s could not run: %w", label, err)
}

// Close removes the files the commands wrote. It is safe on a build that ran
// none.
func (c *commandManifests) Close() {
	if c == nil || c.dir == "" {
		return
	}
	os.RemoveAll(c.dir)
}

// attribute names the command that wrote the manifest a failure is about, and
// reports whether the failure named one.
//
// A manifest is a file while it loads, so a loader's failure names the file.
// The file is the build's own business: what the operator can fix is the
// command, so every file the commands wrote is replaced by the command's
// label.
func (c *commandManifests) attribute(err error) (error, bool) {
	if c == nil || err == nil {
		return err, false
	}
	text, named := err.Error(), false
	for _, file := range c.files {
		if !strings.Contains(text, file) {
			continue
		}
		text = strings.ReplaceAll(text, file, c.labels[file])
		named = true
	}
	if !named {
		return err, false
	}
	return &relabeledError{text: text, err: err}, true
}

// relabeledError is a loader's failure whose manifest paths are the commands
// that printed them. It unwraps to the failure it was given, so a caller that
// classifies the loader's error still reads through it.
type relabeledError struct {
	text string
	err  error
}

// Error returns the failure with its commands named.
func (e *relabeledError) Error() string { return e.text }

// Unwrap returns the loader's own failure.
func (e *relabeledError) Unwrap() error { return e.err }
