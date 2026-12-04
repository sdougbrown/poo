package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	cliregistry "github.com/sdougbrown/cli-registry"
)

// runManifestCommands runs each command synchronously and returns its standard
// output as an in-memory manifest Source, in the order the commands are named.
//
// Standard input is not connected, so a command that reads it fails instead of
// hanging. A command that runs past manifestCommandTimeout is stopped, so a
// command that waits on something no manifest will unblock fails the build
// instead of hanging it. The host environment is inherited as it is, and
// nothing is expanded here: a manifest's own references resolve when the
// session runs, not when the manifest is loaded.
func runManifestCommands(commands [][]string) ([]cliregistry.Source, error) {
	if len(commands) == 0 {
		return nil, nil
	}
	sources := make([]cliregistry.Source, 0, len(commands))
	for _, argv := range commands {
		data, err := runManifestCommand(argv)
		if err != nil {
			return nil, err
		}
		sources = append(sources, cliregistry.Source{
			Name:   commandLabel(argv),
			Data:   data,
			Format: cliregistry.FormatJSON,
		})
	}
	return sources, nil
}

// pathSources converts resolved filesystem paths into Path sources.
func pathSources(paths []string) []cliregistry.Source {
	sources := make([]cliregistry.Source, len(paths))
	for i, path := range paths {
		sources[i] = cliregistry.Source{Path: path}
	}
	return sources
}

// errorFromCommand reports whether a loader error names one of the
// command-produced sources.
func errorFromCommand(err error, sources []cliregistry.Source) bool {
	if err == nil || len(sources) == 0 {
		return false
	}
	text := err.Error()
	for _, src := range sources {
		if src.Name != "" && strings.Contains(text, src.Name) {
			return true
		}
	}
	return false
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
	ctx, cancel := context.WithTimeout(context.Background(), manifestCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = nil
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s did not finish within %s: %w", label, manifestCommandTimeout, ctx.Err())
		}
		return nil, commandFailure(label, err, stderr.Bytes())
	}
	return stdout.Bytes(), nil
}

// manifestCommandTimeout bounds one manifest command's run. It is a fixed
// budget, not a setting: a manifest command is a build-time convenience, and
// a command that needs tuning belongs behind a wrapper that finishes or
// fails on its own.
var manifestCommandTimeout = 30 * time.Second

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
