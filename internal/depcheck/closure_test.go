package depcheck_test

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestAReadOnlyBinaryLinksNoToolItDidNotLink covers the composition
// gate: a binary built from the exported factory, the search profile,
// read, grep and the openai provider links what it composes, and not the
// tools it left out.
//
// The subject is the read-only binary the conformance suite runs
// (wire/conformance/testdata/readonly).
func TestAReadOnlyBinaryLinksNoToolItDidNotLink(t *testing.T) {
	root := moduleRoot(t)
	modulePath := modulePathOf(t, root)
	touchGoFiles(t, root)

	deps := listDeps(t, root, "./wire/conformance/testdata/readonly")

	for _, excluded := range []string{"tool/bash", "tool/edit", "tool/cliregistry", "tool/codemode", "tool/fetch", "ext/codemode/starlark", "ext/codemode/quickjs", "safety/exec/bwrap", "ext/mcp", "tool/callmcp", "ui/viewhost", "ui/viewhost/plugin", "ui/tui"} {
		if slices.Contains(deps, modulePath+"/"+excluded) {
			t.Errorf("the read-only binary links %s", modulePath+"/"+excluded)
		}
	}
	// The MCP client is what links the SDK, and the read-only binary
	// links no launcher for it: nothing of the client's — its own
	// package, its tool, or the SDK itself — may reach a binary that
	// never asked for one.
	for _, dep := range deps {
		if strings.HasPrefix(dep, "github.com/modelcontextprotocol/go-sdk") {
			t.Errorf("the read-only binary links %s", dep)
		}
	}
	// The UI plugins' interpreter comes with the view host, and the
	// codemode engine that shares it is excluded above: a read-only
	// binary links no Starlark at all.
	for _, dep := range deps {
		if strings.HasPrefix(dep, "go.starlark.net/") {
			t.Errorf("the read-only binary links %s", dep)
		}
	}
	// The view surface is the stock binary's choice: a binary that links
	// no view host and no TUI links none of the terminal toolkit either.
	// The toolkit's modules live under both roots — the v2 interfaces on
	// charm.land, the shared text and terminal pieces on
	// github.com/charmbracelet — and the repl's renderer needs the second
	// root, so a leak of either lands here. The umpire evaluator is not
	// on this list, because the cli registry the read-only binary
	// composes links it for its own schemas.
	for _, dep := range deps {
		if strings.HasPrefix(dep, "charm.land/") || strings.HasPrefix(dep, "github.com/charmbracelet/") {
			t.Errorf("the read-only binary links %s", dep)
		}
	}
	// The closure the gate is about: a subject that stopped importing
	// what it composes would pass the exclusions by linking nothing.
	for _, included := range []string{
		"config",
		"server",
		"config/profile/search",
		"tool/read",
		"tool/grep",
		"tool/history",
		"provider/openai",
	} {
		if !slices.Contains(deps, modulePath+"/"+included) {
			t.Errorf("the read-only binary does not link %s", modulePath+"/"+included)
		}
	}
}

// listDeps returns the import paths the package's closure holds.
func listDeps(t *testing.T, root, pkg string) []string {
	t.Helper()

	cmd := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", pkg)
	cmd.Dir = root
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("listing the deps of %s: %v\n%s", pkg, err, out)
	}
	return strings.Fields(string(out))
}
