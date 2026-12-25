package auth

import (
	"encoding/json"
	"testing"
)

// TestThePollIntervalFloorsAtTheDefault covers the seconds between device polls:
// an absent or unparseable answer takes the five-second default, an answer below
// five is floored at five, and an answer above nine hundred is clamped at nine
// hundred.
func TestThePollIntervalFloorsAtTheDefault(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer json.Number
		want   int
	}{
		{name: "absent", answer: json.Number(""), want: 5},
		{name: "unparseable", answer: json.Number("soon"), want: 5},
		{name: "zero", answer: json.Number("0"), want: 5},
		{name: "one", answer: json.Number("1"), want: 5},
		{name: "four", answer: json.Number("4"), want: 5},
		{name: "five", answer: json.Number("5"), want: 5},
		{name: "five minutes", answer: json.Number("300"), want: 300},
		{name: "fifteen minutes", answer: json.Number("900"), want: 900},
		{name: "just over the bound", answer: json.Number("901"), want: 900},
		{name: "far over the bound", answer: json.Number("5000"), want: 900},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := pollInterval(c.answer); got != c.want {
				t.Errorf("the interval is %d, want %d", got, c.want)
			}
		})
	}
}
