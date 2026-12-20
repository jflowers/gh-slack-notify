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
	if c.GitHub.User != "jflowers" || len(c.Rules) != 4 {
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

func TestNeedsMaintainerConfig(t *testing.T) {
	c, err := Parse("[github]\nuser = \"jflowers\"\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range c.Defaults.Events {
		if e == event.NeedsMaintainer {
			t.Fatal("needs_maintainer must not be on by default")
		}
	}
	if c.Maintainer.RemindAfter.Duration != 24*time.Hour || c.Maintainer.Ping() != "@maintainers" ||
		c.Maintainer.Summary || c.Maintainer.SummaryTimeout.Duration != 2*time.Minute ||
		c.Maintainer.SummaryAPIURL != "https://api.enmaas.devshift.net/v1" {
		t.Fatalf("defaults: %+v %q", c.Maintainer, c.Maintainer.Ping())
	}
	c, err = Parse(`[github]
user = "jflowers"
[needs_maintainer]
mention_group = "S0123ABCD"
mention_name = "@fullsend-maintainers"
remind_after = "0s"
[[rule]]
[rule.match]
events = ["needs_maintainer"]
[rule.then]
notify = true
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Maintainer.Ping(); got != "<!subteam^S0123ABCD|@fullsend-maintainers>" {
		t.Fatalf("ping = %q", got)
	}
	if c.Maintainer.RemindAfter.Duration != 0 || !c.MayNotify(event.NeedsMaintainer) {
		t.Fatalf("remind_after 0 kept, rule enables it: %+v", c.Maintainer)
	}
	for _, bad := range []string{`mention_group = "fullsend"`, `mention_name = "a b"`, `remind_after = "-1h"`, `summary_timeout = "-1m"`, `summary = true`, `summary_api_url = "http://x"`} {
		if _, err := Parse("[github]\nuser = \"jflowers\"\n[needs_maintainer]\n" + bad + "\n"); err == nil {
			t.Errorf("%s should be rejected", bad)
		}
	}
}

func TestWebhookRoutesAndAuthor(t *testing.T) {
	c, err := Parse(`[github]
user = "jflowers"
[needs_maintainer]
author_slack_id = "W0JAYFLOW1"
[[rule]]
[rule.match]
events = ["needs_maintainer"]
[rule.then]
notify = true
route = ["webhook:fullsend", "dm"]
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.WebhookNames(); len(got) != 1 || got[0] != "fullsend" {
		t.Errorf("WebhookNames = %v", got)
	}
	if c.Maintainer.AuthorPing() != "<@W0JAYFLOW1>" {
		t.Errorf("AuthorPing = %q", c.Maintainer.AuthorPing())
	}
	for _, bad := range []string{`route = ["webhook:"]`, `route = ["webhook:Bad Name"]`, `route = ["hook:x"]`} {
		if _, err := Parse("[github]\nuser = \"jflowers\"\n[defaults]\n" + bad + "\n"); err == nil {
			t.Errorf("%s should be rejected", bad)
		}
	}
	if _, err := Parse("[github]\nuser = \"jflowers\"\n[needs_maintainer]\nauthor_slack_id = \"jflowers\"\n"); err == nil {
		t.Error("author_slack_id must be a member ID")
	}
}

func TestWorkspaceRoutes(t *testing.T) {
	c, err := Parse(`[github]
user = "jflowers"
[defaults]
route = ["work:#forum-fullsend-ai", "dm"]
[[rule]]
[rule.match]
orgs = ["x"]
[rule.then]
route = ["work:C0123ABCD", "home-2:#gh", "webhook:fullsend"]
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.WorkspaceNames(); len(got) != 2 || got[0] != "home-2" || got[1] != "work" {
		t.Errorf("WorkspaceNames = %v", got)
	}
	for _, bad := range []string{`route = ["work:"]`, `route = ["work:forum"]`, `route = ["Work:#x"]`, `route = ["work:D0123ABCD"]`, `route = ["webhook:#x"]`} {
		if _, err := Parse("[github]\nuser = \"jflowers\"\n[defaults]\n" + bad + "\n"); err == nil {
			t.Errorf("%s should be rejected", bad)
		}
	}
}
