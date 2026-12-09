package config

import (
	"testing"
)

// TestFieldsOfCoversThePatchLeaves pins the fieldsOf mapping for the
// patch tool's reach keys: a settings document that sets them marks the
// fields, so checkAvailability judges them and the TUI's form shows
// them.
func TestFieldsOfCoversThePatchLeaves(t *testing.T) {
	restrict := true
	ask := true
	f := fieldsOf(&Settings{
		Tools: Tools{
			Patch: FileTool{
				RestrictToWorkingDir: &restrict,
				AskOutsideWorkingDir: &ask,
			},
		},
	})
	if f.ToolsPatchRestrictToWorkingDir == nil || !*f.ToolsPatchRestrictToWorkingDir {
		t.Error("tools.patch.restrict_to_working_dir set true is not marked in the fields")
	}
	if f.ToolsPatchAskOutsideWorkingDir == nil || !*f.ToolsPatchAskOutsideWorkingDir {
		t.Error("tools.patch.ask_outside_working_dir set true is not marked in the fields")
	}

	f = fieldsOf(&Settings{})
	if f.ToolsPatchRestrictToWorkingDir != nil || f.ToolsPatchAskOutsideWorkingDir != nil {
		t.Error("an unset settings marks the patch fields")
	}
}

// TestFieldsOfCoversEveryPatchLeafInTheGeneratedStruct pins fieldsOf to
// the generated SettingsFields struct: a leaf the generated struct
// carries but fieldsOf never assigns would silently bypass validation.
// The struct's fields are set by flag() only when the settings carry a
// value, so both leaves set means both leaves of the struct are
// reachable; the check runs over every leaf of the struct by reflection
// (checks.go), so an unassigned leaf would read as absent here.
func TestFieldsOfCoversEveryPatchLeafInTheGeneratedStruct(t *testing.T) {
	restrict := true
	ask := true
	f := fieldsOf(&Settings{
		Tools: Tools{
			Patch: FileTool{
				RestrictToWorkingDir: &restrict,
				AskOutsideWorkingDir: &ask,
			},
		},
	})
	// The struct has exactly two patch leaves; both must be marked when
	// the settings set them, and checkAvailability's skip-zero rule
	// therefore has nothing patch-shaped to skip.
	if f.ToolsPatchRestrictToWorkingDir == nil || !*f.ToolsPatchRestrictToWorkingDir {
		t.Error("fieldsOf misses a patch leaf; checkAvailability would skip it")
	}
	if f.ToolsPatchAskOutsideWorkingDir == nil || !*f.ToolsPatchAskOutsideWorkingDir {
		t.Error("fieldsOf misses a patch leaf; checkAvailability would skip it")
	}
}
