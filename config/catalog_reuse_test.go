package config

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/sdougbrown/poo/provider/catalog"
)

func TestSameCatalogInputsCoversOptionsFields(t *testing.T) {
	httpClient := &http.Client{}
	base := catalog.Options{
		Settings:     catalog.Settings{Roles: map[string]string{"chat": "a"}},
		File:         catalog.FileSettings{},
		StateDir:     "/tmp/state-a",
		DiscoveryTTL: time.Minute,
		HTTPClient:   httpClient,
		ProbeTimeout: 5 * time.Second,
		UserAgent:    "poo/1",
		ProbeCLI:     probeCLIEndpoint,
		EndpointKey:  func(string, catalog.Credential) string { return "" },
		Cached:       false,
	}
	if !sameCatalogInputs(base, "/cred/a", base, "/cred/a") {
		t.Fatal("identical options did not match")
	}

	otherProbe := func(context.Context, catalog.Endpoint) (map[string]catalog.Discovered, error) { return nil, nil }
	cases := []struct {
		name   string
		mutate func(*catalog.Options, *string)
	}{
		{"credential file", func(_ *catalog.Options, c *string) { *c = "/cred/b" }},
		{"state dir", func(o *catalog.Options, _ *string) { o.StateDir = "/tmp/state-b" }},
		{"discovery ttl", func(o *catalog.Options, _ *string) { o.DiscoveryTTL = 2 * time.Minute }},
		{"http client", func(o *catalog.Options, _ *string) { o.HTTPClient = &http.Client{} }},
		{"probe timeout", func(o *catalog.Options, _ *string) { o.ProbeTimeout = 10 * time.Second }},
		{"user agent", func(o *catalog.Options, _ *string) { o.UserAgent = "poo/2" }},
		{"cached", func(o *catalog.Options, _ *string) { o.Cached = true }},
		{"probe cli nil", func(o *catalog.Options, _ *string) { o.ProbeCLI = nil }},
		{"probe cli different", func(o *catalog.Options, _ *string) { o.ProbeCLI = otherProbe }},
		{"endpoint key nil", func(o *catalog.Options, _ *string) { o.EndpointKey = nil }},
		{"settings", func(o *catalog.Options, _ *string) {
			o.Settings = catalog.Settings{Roles: map[string]string{"chat": "b"}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			other := base
			cred := "/cred/a"
			tc.mutate(&other, &cred)
			if sameCatalogInputs(base, "/cred/a", other, cred) {
				t.Fatalf("expected %s difference to prevent catalog reuse", tc.name)
			}
		})
	}
}
