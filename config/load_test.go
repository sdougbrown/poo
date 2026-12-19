package config_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
)

func TestParseMatchesStrictFieldCasing(t *testing.T) {
	data := []byte(`{"Version":1,"ENDPOINTS":{"x":{"API_KEY_ENV":"FOO"}}}`)
	for name, parse := range map[string]func([]byte, config.Format) (*config.Settings, error){
		"lenient": config.Parse,
		"strict":  config.ParseStrict,
	} {
		t.Run(name, func(t *testing.T) {
			s, err := parse(data, config.FormatJSON)
			if err != nil {
				t.Fatal(err)
			}
			if s.Version != 1 || s.Endpoints["x"].APIKeyEnv != "FOO" || len(s.Warnings()) != 0 {
				t.Fatalf("version = %d, endpoints = %+v, warnings = %v", s.Version, s.Endpoints, s.Warnings())
			}
		})
	}
}

func TestParseWarnsForTwoRuneUnknownKey(t *testing.T) {
	s, err := config.Parse([]byte(`{"version":1,"未来":true}`), config.FormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	if warnings := s.Warnings(); len(warnings) != 1 || !strings.Contains(warnings[0], `"未来"`) {
		t.Errorf("want a warning for the two-rune key, got %v", warnings)
	}
}

func TestParseWalksCaseInsensitiveFields(t *testing.T) {
	s, err := config.Parse([]byte(`{"version":1,"ENDPOINTS":{"x":{"future_flag":true}}}`), config.FormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	if warnings := s.Warnings(); len(warnings) != 1 || !strings.Contains(warnings[0], `"ENDPOINTS.x.future_flag"`) {
		t.Errorf("want a warning for the nested key, got %v", warnings)
	}
	_, err = config.Parse([]byte(`{"version":1,"PERMISSION":{"unmatche":true}}`), config.FormatJSON)
	if err == nil || !strings.Contains(err.Error(), "PERMISSION.unmatche") || !strings.Contains(err.Error(), `did you mean "unmatched"`) {
		t.Errorf("want a nested typo suggestion, got %v", err)
	}
}
