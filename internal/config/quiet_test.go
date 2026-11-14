package config

import (
	"strings"
	"testing"
	"time"
)

func TestQuietWindow(t *testing.T) {
	c, err := Parse(`[github]
user = "jflowers"
[defaults.quiet_hours]
start = "22:00"
end = "07:00"
tz = "America/New_York"
`)
	if err != nil {
		t.Fatal(err)
	}
	q := c.Defaults.QuietHours
	if q.Mode != QuietDigest {
		t.Errorf("mode defaults to digest, got %q", q.Mode)
	}
	ny, _ := time.LoadLocation("America/New_York")
	at := func(d, h, m int) time.Time { return time.Date(2026, 11, d, h, m, 0, 0, ny) }
	cases := []struct {
		t     time.Time
		quiet bool
		end   time.Time
	}{
		{at(13, 21, 59), false, time.Time{}},
		{at(13, 22, 0), true, at(14, 7, 0)},
		{at(13, 23, 30), true, at(14, 7, 0)},
		{at(14, 3, 0), true, at(14, 7, 0)},
		{at(14, 7, 0), false, time.Time{}},
		{at(14, 12, 0), false, time.Time{}},
		{at(14, 4, 0).UTC(), true, at(14, 7, 0)}, // input zone doesn't matter
	}
	for _, c := range cases {
		quiet, end := q.Window(c.t)
		if quiet != c.quiet || !end.Equal(c.end) {
			t.Errorf("%v: got %v %v, want %v %v", c.t, quiet, end, c.quiet, c.end)
		}
	}

	day := &QuietHours{Start: "12:00", End: "13:00", TZ: "UTC"}
	if err := day.validate(); err != nil {
		t.Fatal(err)
	}
	if q, _ := day.Window(time.Date(2026, 11, 13, 12, 30, 0, 0, time.UTC)); !q {
		t.Error("same-day window should be quiet at 12:30")
	}
	if q, _ := day.Window(time.Date(2026, 11, 13, 13, 30, 0, 0, time.UTC)); q {
		t.Error("same-day window should be over at 13:30")
	}
}

func TestQuietValidation(t *testing.T) {
	base := "[github]\nuser = \"jflowers\"\n"
	bad := map[string]string{
		"[defaults.quiet_hours]\nstart = \"22:00\"\nend = \"7am\"\ntz = \"UTC\"":                 "not HH:MM",
		"[defaults.quiet_hours]\nstart = \"22:00\"\nend = \"07:00\"":                             "tz is required",
		"[defaults.quiet_hours]\nstart = \"22:00\"\nend = \"07:00\"\ntz = \"Mars/Olympus\"":      "tz",
		"[defaults.quiet_hours]\nstart = \"22:00\"\nend = \"22:00\"\ntz = \"UTC\"":               "same",
		"[defaults.quiet_hours]\nstart = \"22:00\"\nend = \"07:00\"\ntz = \"UTC\"\nmode = \"x\"": "mode",
		"[defaults.quiet_hours]\ntz = \"UTC\"":                                                   "leave the table empty",
	}
	for text, want := range bad {
		if _, err := Parse(base + text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want error containing %q, got %v", text, want, err)
		}
	}
	// An empty table in a rule turns quiet hours off and is enough of a "then".
	c, err := Parse(base + "[[rule]]\n[rule.match]\nevents = [\"mention\"]\n[rule.then]\nquiet_hours = {}\n")
	if err != nil {
		t.Fatal(err)
	}
	if q := c.Rules[0].Then.QuietHours; q == nil || !q.Off() {
		t.Fatalf("quiet_hours = {} should parse as off: %+v", q)
	}
}
