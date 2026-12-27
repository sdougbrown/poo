package jobspec

import (
	"slices"
	"testing"
)

func TestActions(t *testing.T) {
	for _, tc := range []struct {
		canDetach bool
		want      []string
	}{
		{false, []string{"list", "inspect", "cancel", "yield"}},
		{true, []string{"list", "inspect", "cancel", "detach", "yield"}},
	} {
		if got := AllowedActions(tc.canDetach); !slices.Equal(got, tc.want) {
			t.Errorf("AllowedActions(%t) = %v, want %v", tc.canDetach, got, tc.want)
		}
		if got := HasSideEffects(tc.canDetach); got != tc.canDetach {
			t.Errorf("HasSideEffects(%t) = %t", tc.canDetach, got)
		}
	}
	for _, a := range []string{"list", "inspect", "cancel", "detach", "yield"} {
		if got := ActionIsSideEffecting(a); got != (a == "detach") {
			t.Errorf("ActionIsSideEffecting(%q) = %t", a, got)
		}
	}
}

func TestValidate(t *testing.T) {
	const (
		forbidden = "detaching services is not permitted in this environment"
		noTarget  = `jobs action "list" or "yield" does not accept a job identifier`
		required  = "jobs action requires a non-empty job identifier"
	)
	for _, tc := range []struct {
		action, job                  *string
		canDetach                    bool
		wantAction, wantJob, wantErr string
	}{
		{nil, nil, false, "list", "", ""},
		{new("list"), nil, true, "list", "", ""},
		{new("inspect"), new("j1"), false, "inspect", "j1", ""},
		{new("inspect"), new("feed:timer"), true, "inspect", "feed:timer", ""},
		{new("inspect"), nil, false, "", "", required},
		{new("inspect"), new(""), true, "", "", required},
		{new("cancel"), new("j1"), false, "cancel", "j1", ""},
		{new("detach"), new("j1"), true, "detach", "j1", ""},
		{new("yield"), nil, false, "yield", "", ""},
		{new("yield"), new("j1"), false, "", "", noTarget},
		{new("yield"), new(""), true, "", "", noTarget},
		{new(""), nil, false, "", "", "jobs action must be one of: list, inspect, cancel, yield"},
		{new("stop"), nil, true, "", "", "jobs action must be one of: list, inspect, cancel, detach, yield"},
		{nil, new("j1"), false, "", "", noTarget},
		{new("list"), new(""), true, "", "", noTarget},
		{new("list"), new("j1"), true, "", "", noTarget},
		{new("cancel"), nil, false, "", "", required},
		{new("cancel"), new(""), true, "", "", required},
		{new("detach"), nil, true, "", "", required},
		{new("detach"), new(""), true, "", "", required},
		{new("detach"), new("j1"), false, "", "", forbidden},
		{new("detach"), nil, false, "", "", forbidden},
	} {
		a, j, err := Validate(tc.action, tc.job, tc.canDetach)
		if a != tc.wantAction || j != tc.wantJob || (err != nil) != (tc.wantErr != "") || err != nil && err.Error() != tc.wantErr {
			t.Errorf("got (%q, %q, %v), want (%q, %q, %q)", a, j, err, tc.wantAction, tc.wantJob, tc.wantErr)
		}
	}
}
