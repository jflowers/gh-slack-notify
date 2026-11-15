package config

import (
	"strings"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/event"
)

func TestLoadExample(t *testing.T) {
	c, err := Load("../../config.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHub.User != "jflowers" || len(c.Rules) != 3 {
		t.Fatalf("user=%q rules=%d", c.GitHub.User, len(c.Rules))
	}
	if c.GitHub.PollInterval.Duration != 60*time.Second {
		t.Errorf("poll interval default = %v", c.GitHub.PollInterval)
	}
	r := c.Rules[2]
	if r.Then.IgnoreAuthors == nil || len(*r.Then.IgnoreAuthors) != 0 {
		t.Errorf("ignore_authors = [] should decode to a set, empty list; got %v", r.Then.IgnoreAuthors)
	}
	if c.Rules[0].Then.IgnoreAuthors != nil {
		t.Error("unset ignore_authors should stay nil")
	}
}

func TestDefaults(t *testing.T) {
	c, err := Parse(`[github]
user = "me"`)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Defaults.Events) != len(event.AllTypes) {
		t.Errorf("events default = %v", c.Defaults.Events)
	}
	if strings.Join(c.Defaults.Route, ",") != "dm" {
		t.Errorf("route default = %v", c.Defaults.Route)
	}
	if strings.Join(c.Defaults.IgnoreAuthors, ",") != "*[bot]" {
		t.Errorf("ignore default = %v", c.Defaults.IgnoreAuthors)
	}
	if !c.IgnoreSelf() || !c.RequireApproval() || !c.RequireChecks() {
		t.Error("boolean defaults should be true")
	}
	// An explicitly empty list is respected.
	c, err = Parse("[github]\nuser = \"me\"\n[defaults]\nignore_authors = []\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Defaults.IgnoreAuthors) != 0 {
		t.Errorf("explicit empty ignore list overridden: %v", c.Defaults.IgnoreAuthors)
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]string{
		"missing user":    `[defaults]` + "\n" + `route = ["dm"]`,
		"unknown key":     "[github]\nuser = \"me\"\ntypo = 1\n",
		"bad event":       "[github]\nuser = \"me\"\n[defaults]\nevents = [\"closed\"]\n",
		"bad route":       "[github]\nuser = \"me\"\n[defaults]\nroute = [\"general\"]\n",
		"bad dm user":     "[github]\nuser = \"me\"\n[slack]\ndm_user = \"jay\"\n",
		"empty then":      "[github]\nuser = \"me\"\n[[rule]]\n[rule.match]\norgs = [\"x\"]\n",
		"bad kind":        "[github]\nuser = \"me\"\n[[rule]]\n[rule.match]\nkind = \"discussion\"\n[rule.then]\nnotify = false\n",
		"short poll":      "[github]\nuser = \"me\"\npoll_interval = \"1s\"\n",
		"bad rule route":  "[github]\nuser = \"me\"\n[[rule]]\n[rule.then]\nroute = [\"#Bad Name\"]\n",
		"bad rule events": "[github]\nuser = \"me\"\n[[rule]]\n[rule.match]\nevents = [\"x\"]\n[rule.then]\nnotify = true\n",
	}
	for name, text := range cases {
		if _, err := Parse(text); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestGlob(t *testing.T) {
	cases := []struct {
		p, s string
		want bool
	}{
		{"*[bot]", "dependabot[bot]", true},
		{"*[bot]", "robot", false}, // not a character class
		{"jflowers/*", "jflowers/gh-hud", true},
		{"jflowers/*", "complytime/x", false},
		{"Complytime", "complytime", true},
		{"gh-?ud", "gh-hud", true},
		{"*", "", true},
		{"a*b*c", "axxbyyc", true},
		{"a*b*c", "axxbyy", false},
		{"", "", true},
		{"", "x", false},
	}
	for _, c := range cases {
		if got := Glob(c.p, c.s); got != c.want {
			t.Errorf("Glob(%q, %q) = %v, want %v", c.p, c.s, got, c.want)
		}
	}
}
