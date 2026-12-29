package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// argsCapturingPoo returns a fake poo that records its arguments to
// capture before behaving like logWritingPoo.
func argsCapturingPoo(t *testing.T, capture string) string {
	t.Helper()
	return fakePoo(t, `
args=""
for a in "$@"; do
  args="$args|$a"
done
printf '%s' "$args" > "`+capture+`"
`+logWritingPoo)
}

func TestRunPooPassesProfileAndSettingsToPoo(t *testing.T) {
	fixtureRoot := fakeFixture(t, "fix-a", "old\n")
	taskRoot := filepath.Join(filepath.Dir(fixtureRoot), "tasks")
	task := fakeTask(t, taskRoot, "fix-a", "fix-a", "fixed")

	settingsPath := filepath.Join(t.TempDir(), "eval.settings.yaml")
	if err := os.WriteFile(settingsPath, []byte("model: m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	capture := filepath.Join(t.TempDir(), "args.txt")
	runner := NewRunner(RunOptions{
		Models:    []Model{{Name: "m", Endpoint: "http://x", ModelID: "m", ContextLimit: 32768}},
		Tasks:     []Task{task},
		TaskRoot:  taskRoot,
		Seeds:     1,
		Out:       out,
		RunsDir:   filepath.Join(t.TempDir(), "work"),
		PooBinary: argsCapturingPoo(t, capture),
		Profile:   "search",
		Settings:  settingsPath,
		Sandbox:   SandboxNone,
	})
	report, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	res := report.Results[0]
	if !res.Success {
		t.Fatalf("the run did not succeed: %+v", res)
	}
	if res.Metrics.SettleReason != "end_turn" {
		t.Errorf("the settle reason is %q, want end_turn", res.Metrics.SettleReason)
	}

	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("reading the captured arguments: %v", err)
	}
	args := string(data)
	if !strings.Contains(args, "|--profile|search") {
		t.Errorf("the arguments are %q, want --profile search", args)
	}
	if !strings.Contains(args, "|--settings|"+settingsPath) {
		t.Errorf("the arguments are %q, want --settings %s", args, settingsPath)
	}
	if report.Profile != "search" {
		t.Errorf("the report's profile is %q, want search", report.Profile)
	}
	if report.Settings != "eval.settings.yaml" {
		t.Errorf("the report's settings is %q, want eval.settings.yaml", report.Settings)
	}

	if err := WriteReport(out, report); err != nil {
		t.Fatalf("writing the report: %v", err)
	}
	jsonData, err := os.ReadFile(filepath.Join(out, "report.json"))
	if err != nil {
		t.Fatalf("reading report.json: %v", err)
	}
	var stored Report
	if err := json.Unmarshal(jsonData, &stored); err != nil {
		t.Fatalf("parsing report.json: %v", err)
	}
	if stored.Profile != "search" || stored.Settings != "eval.settings.yaml" {
		t.Errorf("report.json holds profile %q and settings %q, want search and eval.settings.yaml", stored.Profile, stored.Settings)
	}
	if strings.Contains(string(jsonData), filepath.Dir(settingsPath)) {
		t.Errorf("report.json leaks the settings file's machine-local directory: %s", jsonData)
	}
	markdown, err := os.ReadFile(filepath.Join(out, "report.md"))
	if err != nil {
		t.Fatalf("reading report.md: %v", err)
	}
	for _, needle := range []string{"- profile: search", "- settings: eval.settings.yaml"} {
		if !strings.Contains(string(markdown), needle) {
			t.Errorf("report.md does not mention %q:\n%s", needle, markdown)
		}
	}
	if strings.Contains(string(markdown), filepath.Dir(settingsPath)) {
		t.Errorf("report.md leaks the settings file's machine-local directory:\n%s", markdown)
	}
}

func TestTheRunnerMakesASettingsPathAbsolute(t *testing.T) {
	base := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	if err := os.WriteFile(filepath.Join(base, "relative.yaml"), []byte("model: m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixtureRoot := fakeFixture(t, "fix-a", "old\n")
	taskRoot := filepath.Join(filepath.Dir(fixtureRoot), "tasks")
	task := fakeTask(t, taskRoot, "fix-a", "fix-a", "fixed")

	capture := filepath.Join(t.TempDir(), "args.txt")
	runner := NewRunner(RunOptions{
		Models:    []Model{{Name: "m", Endpoint: "http://x", ModelID: "m", ContextLimit: 32768}},
		Tasks:     []Task{task},
		TaskRoot:  taskRoot,
		Seeds:     1,
		Out:       filepath.Join(base, "out"),
		RunsDir:   filepath.Join(base, "work"),
		PooBinary: argsCapturingPoo(t, capture),
		Settings:  "relative.yaml",
		Sandbox:   SandboxNone,
	})
	report, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	res := report.Results[0]
	if !res.Success {
		t.Fatalf("the run did not succeed: %+v", res)
	}
	if res.Metrics.SettleReason != "end_turn" {
		t.Errorf("the settle reason is %q, want end_turn", res.Metrics.SettleReason)
	}

	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("reading the captured arguments: %v", err)
	}
	resolved, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(resolved, "relative.yaml")
	if !strings.Contains(string(data), "|--settings|"+want) {
		t.Errorf("the arguments are %q, want --settings %s", data, want)
	}
}

func TestASettingsFileThatIsMissingOrNotRegularFailsBeforeAnyCellRuns(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	dir := t.TempDir()
	cases := []struct {
		name     string
		settings string
	}{
		{name: "missing", settings: missing},
		{name: "directory", settings: dir},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixtureRoot := fakeFixture(t, "fix-a", "old\n")
			taskRoot := filepath.Join(filepath.Dir(fixtureRoot), "tasks")
			task := fakeTask(t, taskRoot, "fix-a", "fix-a", "fixed")

			marker := filepath.Join(t.TempDir(), "ran")
			poo := fakePoo(t, "touch \""+marker+"\"\n"+logWritingPoo)
			runner := NewRunner(RunOptions{
				Models:    []Model{{Name: "m", Endpoint: "http://x", ModelID: "m", ContextLimit: 32768}},
				Tasks:     []Task{task},
				TaskRoot:  taskRoot,
				Seeds:     1,
				Out:       filepath.Join(t.TempDir(), "out"),
				RunsDir:   filepath.Join(t.TempDir(), "work"),
				PooBinary: poo,
				Settings:  tc.settings,
				Sandbox:   SandboxNone,
			})
			_, err := runner.Run(context.Background())
			if err == nil {
				t.Fatal("the run went ahead with a settings file poo could not read")
			}
			if !strings.HasPrefix(err.Error(), "eval:") {
				t.Errorf("the error is %q, want an eval: error", err)
			}
			if !strings.Contains(err.Error(), tc.settings) {
				t.Errorf("the error is %q, want it to name %s", err, tc.settings)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Error("a cell ran despite the invalid settings file")
			}
		})
	}
}
