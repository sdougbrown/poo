package config

import (
	"errors"
	"testing"

	poo "github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/feed"
)

func TestAdHocFeedErrorMapsRunnerSentinels(t *testing.T) {
	cases := []struct {
		name string
		in   error
		want error
	}{
		{"nil", nil, nil},
		{"command failed", feed.ErrCommandFailed, poo.ErrAdHocCommandFailed},
		{"malformed output", feed.ErrMalformedOutput, poo.ErrAdHocMalformedOutput},
		{"start failed", feed.ErrStartFailed, poo.ErrAdHocStartFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := adHocFeedError(c.in)
			if c.want == nil {
				if got != nil {
					t.Fatalf("got %v, want nil", got)
				}
				return
			}
			if !errors.Is(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
	other := errors.New("something else")
	if got := adHocFeedError(other); !errors.Is(got, other) || errors.Is(got, poo.ErrAdHocCommandFailed) {
		t.Errorf("unclassified error = %v, want it passed through", got)
	}
}
