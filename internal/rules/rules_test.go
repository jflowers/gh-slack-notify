package rules

import (
	"strings"
	"testing"

	"github.com/jflowers/gh-slack-notify/internal/config"
	"github.com/jflowers/gh-slack-notify/internal/event"
)

const cfgText = `
[github]
user = "jflowers"

[defaults]
events = ["mention", "comment", "changes_requested", "approved"]
route = ["dm"]
ignore_authors = ["*[bot]"]

[[rule]]
name = "complytime channel"
[rule.match]
orgs = ["complytime"]
[rule.then]
route = ["#gh-complytime"]

[[rule]]
name = "odh quiet"
[rule.match]
orgs = ["opendatahub-io"]
events = ["comment"]
[rule.then]
notify = false

[[rule]]
name = "own repos want bots"
[rule.match]
repos = ["jflowers/*"]
[rule.then]
ignore_authors = []

[[rule]]
name = "ready only for gh-hud"
[rule.match]
repos = ["jflowers/gh-hud"]
events = ["ready_to_merge"]
[rule.then]
notify = true

[[rule]]
name = "complytime docs PRs muted"
[rule.match]
orgs = ["complytime"]
labels = ["docs"]
kind = "pr"
[rule.then]
notify = false

[[rule]]
name = "dewey learnings PRs muted"
[rule.match]
titles = ["chore(dewey): *"]
[rule.then]
notify = false

[[rule]]
name = "but mentions from alice always"
[rule.match]
authors = ["alice"]
events = ["mention"]
[rule.then]
notify = true
route = ["dm", "#urgent"]
`

func TestEvaluate(t *testing.T) {
	c, err := config.Parse(cfgText)
	if err != nil {
		t.Fatal(err)
	}
	ev := func(typ event.Type, repo, actor string, mod ...func(*event.Event)) event.Event {
		e := event.Event{Type: typ, Repo: repo, Actor: actor, Kind: event.PR, Number: 1}
		for _, m := range mod {
			m(&e)
		}
		return e
	}
	docs := func(e *event.Event) { e.Labels = []string{"Docs"} }
	issue := func(e *event.Event) { e.Kind = event.Issue }
	dewey := func(e *event.Event) { e.Title = "chore(dewey): store learnings from jflowers@wombat" }
	other := func(e *event.Event) { e.Title = "fix: chore(dewey): not at the start" }

	cases := []struct {
		name   string
		e      event.Event
		notify bool
		route  string
		reason string
	}{
		{"default dm", ev(event.Comment, "other/x", "bob"), true, "dm", ""},
		{"org route", ev(event.Approved, "complytime/a", "bob"), true, "#gh-complytime", ""},
		{"org mute by event", ev(event.Comment, "opendatahub-io/a", "bob"), false, "", "muted by odh quiet"},
		{"other event in muted org", ev(event.Mention, "opendatahub-io/a", "bob"), true, "dm", ""},
		{"bot ignored by default", ev(event.Comment, "other/x", "coderabbitai[bot]"), false, "", "ignored"},
		{"bot allowed in own repos", ev(event.Comment, "jflowers/gh-hud", "coderabbitai[bot]"), true, "dm", ""},
		{"type off by default", ev(event.ReadyToMerge, "other/x", ""), false, "", "defaults.events"},
		{"type enabled by rule", ev(event.ReadyToMerge, "jflowers/gh-hud", ""), true, "dm", ""},
		{"label + kind mute", ev(event.Comment, "complytime/a", "bob", docs), false, "", "complytime docs"},
		{"label rule skips issues", ev(event.Comment, "complytime/a", "bob", docs, issue), true, "#gh-complytime", ""},
		{"title glob mutes", ev(event.Approved, "jflowers/gh-hud", "uf-divisor", dewey), false, "", "dewey learnings"},
		{"title glob mutes ready", ev(event.ReadyToMerge, "jflowers/gh-hud", "", dewey), false, "", "dewey learnings"},
		{"title glob is anchored", ev(event.Approved, "jflowers/gh-hud", "uf-divisor", other), true, "dm", ""},
		{"last match wins", ev(event.Mention, "complytime/a", "alice", docs), true, "dm,#urgent", ""},
	}
	for _, tc := range cases {
		d := Evaluate(c, tc.e)
		if d.Notify != tc.notify {
			t.Errorf("%s: notify=%v want %v (reason %q, matched %v)", tc.name, d.Notify, tc.notify, d.Reason, d.Matched)
			continue
		}
		if tc.notify && strings.Join(d.Route, ",") != tc.route {
			t.Errorf("%s: route=%v want %s", tc.name, d.Route, tc.route)
		}
		if !tc.notify && !strings.Contains(d.Reason, tc.reason) {
			t.Errorf("%s: reason=%q want it to contain %q", tc.name, d.Reason, tc.reason)
		}
	}
}

func TestAuthorsMatchNeedsActor(t *testing.T) {
	c, err := config.Parse(`[github]
user = "me"
[[rule]]
[rule.match]
authors = ["*"]
[rule.then]
notify = false`)
	if err != nil {
		t.Fatal(err)
	}
	// ready_to_merge has no actor, so an authors rule must not match it.
	if d := Evaluate(c, event.Event{Type: event.ReadyToMerge, Repo: "a/b"}); !d.Notify {
		t.Errorf("authors rule matched an actor-less event: %+v", d)
	}
}
