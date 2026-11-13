package classify

import (
	"context"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/fake"
	"github.com/jflowers/gh-slack-notify/internal/github"
)

var t0 = time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

func at(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }

func u(login string) github.User { return github.User{Login: login} }

func pr(n int, author string) github.Issue {
	return github.Issue{ID: int64(1000 + n), Number: n, Title: "PR", User: u(author), CreatedAt: at(-100), PullRequest: &struct{}{}, HTMLURL: "https://github.com/o/r/pull/1", State: "open"}
}

func TestMentions(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{"hey @jflowers can you look", true},
		{"@JFlowers ping", true},
		{"cc @jflowers.", true},
		{"(@jflowers)", true},
		{"@jflowers-bot did it", false},
		{"@jflowers2", false},
		{"mail jay@jflowers.dev", false},
		{"see org/@jflowers", false},
		{"> @jflowers said this\nok", false},
		{"`@jflowers`", false},
		{"```\n@jflowers\n```", false},
		{"```\ncode\n```\nthen @jflowers", true},
		{"nothing here", false},
	}
	for _, c := range cases {
		if got := Mentions(c.body, "jflowers"); got != c.want {
			t.Errorf("Mentions(%q) = %v, want %v", c.body, got, c.want)
		}
	}
}

func TestThreadOnMyPR(t *testing.T) {
	g := fake.New()
	g.Put("o/r", &fake.Thread{
		Issue: pr(1, "jflowers"),
		Comments: []github.Comment{
			{ID: 1, Body: "old", User: u("bob"), CreatedAt: at(-30)},              // before since
			{ID: 2, Body: "looks good", User: u("bob"), CreatedAt: at(1)},         // comment on my PR
			{ID: 3, Body: "thanks @jflowers", User: u("carol"), CreatedAt: at(2)}, // mention wins over comment
			{ID: 4, Body: "my own reply", User: u("jflowers"), CreatedAt: at(3)},  // self
		},
		Reviews: []github.Review{
			{ID: 10, State: "APPROVED", User: u("dave"), SubmittedAt: at(4)},
			{ID: 11, State: "CHANGES_REQUESTED", Body: "fix it", User: u("erin"), SubmittedAt: at(5)},
			{ID: 12, State: "COMMENTED", Body: "", User: u("frank"), SubmittedAt: at(6)}, // inline-only review
			{ID: 13, State: "PENDING", User: u("gina"), SubmittedAt: at(7)},
			{ID: 14, State: "APPROVED", User: u("hank"), SubmittedAt: at(-20)},          // old
			{ID: 15, State: "COMMENTED", Body: "", User: u("ivan"), SubmittedAt: at(8)}, // empty, no inline
			{ID: 16, State: "DISMISSED", Body: "", User: u("judy"), SubmittedAt: at(9)}, // its inline comments stay quiet
		},
		ReviewComments: []github.Comment{
			{ID: 20, ReviewID: 12, Body: "nit: rename", User: u("frank"), CreatedAt: at(6), HTMLURL: "inline-20"},
			{ID: 21, ReviewID: 12, Body: "and this", User: u("frank"), CreatedAt: at(6)},
			{ID: 22, ReviewID: 11, Body: "@jflowers see here", User: u("erin"), CreatedAt: at(5)},
			{ID: 23, ReviewID: 16, Body: "dismissed nit", User: u("judy"), CreatedAt: at(9)},
		},
	})
	c := Classifier{User: "jflowers", IgnoreSelf: true}
	evs, err := c.Thread(context.Background(), g, "o/r", 1, t0)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		id string
		t  event.Type
	}{
		{"comment:2", event.Comment},
		{"comment:3", event.Mention},
		{"review:10", event.Approved},
		{"review:11", event.Mention}, // changes requested, but an inline comment mentions me
		{"review:12", event.Comment},
	}
	if len(evs) != len(want) {
		for _, e := range evs {
			t.Logf("got %s %s", e.ID, e.Type)
		}
		t.Fatalf("got %d events, want %d", len(evs), len(want))
	}
	for i, w := range want {
		if evs[i].ID != w.id || evs[i].Type != w.t {
			t.Errorf("event %d = %s/%s, want %s/%s", i, evs[i].ID, evs[i].Type, w.id, w.t)
		}
	}
	if evs[3].ReviewState != "CHANGES_REQUESTED" || evs[3].Verb() != "requested changes on" {
		t.Errorf("mention-from-review should keep its review state: %+v", evs[3])
	}
	if e := evs[4]; e.InlineCount != 2 || e.Body != "nit: rename" || e.URL != "inline-20" {
		t.Errorf("inline-only review should take its first inline comment: %+v", e)
	}
}

func TestThreadNotMine(t *testing.T) {
	g := fake.New()
	iss := pr(2, "someone")
	g.Put("o/r", &fake.Thread{
		Issue: iss,
		Comments: []github.Comment{
			{ID: 1, Body: "random chatter", User: u("bob"), CreatedAt: at(1)},
			{ID: 2, Body: "@jflowers thoughts?", User: u("bob"), CreatedAt: at(2)},
		},
		Reviews: []github.Review{
			{ID: 10, State: "APPROVED", User: u("dave"), SubmittedAt: at(3)},
		},
	})
	evs, err := Classifier{User: "jflowers", IgnoreSelf: true}.Thread(context.Background(), g, "o/r", 2, t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].ID != "comment:2" || evs[0].Type != event.Mention {
		t.Fatalf("on someone else's PR only mentions count; got %+v", evs)
	}
}

func TestOpeningPostMention(t *testing.T) {
	g := fake.New()
	iss := github.Issue{ID: 77, Number: 3, Title: "Bug", User: u("bob"), Body: "cc @jflowers", CreatedAt: at(1)}
	g.Put("o/r", &fake.Thread{Issue: iss})
	evs, err := Classifier{User: "jflowers", IgnoreSelf: true}.Thread(context.Background(), g, "o/r", 3, t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].ID != "issue:77" || evs[0].Kind != event.Issue {
		t.Fatalf("got %+v", evs)
	}
}

func TestAssess(t *testing.T) {
	base := github.PR{Detailed: true, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ReviewDecision: "APPROVED", ChecksState: "SUCCESS"}
	strict := ReadyRules{RequireApproval: true, RequireChecks: true}
	mod := func(f func(*github.PR)) github.PR { p := base; f(&p); return p }
	cases := []struct {
		name string
		pr   github.PR
		r    ReadyRules
		want Readiness
	}{
		{"clean", base, strict, Ready},
		{"unknown", mod(func(p *github.PR) { p.Mergeable = "UNKNOWN" }), strict, Unknown},
		{"unknown state", mod(func(p *github.PR) { p.MergeStateStatus = "UNKNOWN" }), strict, Unknown},
		{"draft", mod(func(p *github.PR) { p.Draft = true }), strict, NotReady},
		{"conflict", mod(func(p *github.PR) { p.Mergeable = "CONFLICTING" }), strict, NotReady},
		{"blocked", mod(func(p *github.PR) { p.MergeStateStatus = "BLOCKED" }), strict, NotReady},
		{"no approval", mod(func(p *github.PR) { p.ReviewDecision = "" }), strict, NotReady},
		{"no approval ok", mod(func(p *github.PR) { p.ReviewDecision = "" }), ReadyRules{RequireChecks: true}, Ready},
		{"no checks counts as success", mod(func(p *github.PR) { p.ChecksState = "" }), strict, Ready},
		{"pending checks", mod(func(p *github.PR) { p.ChecksState = "PENDING" }), strict, NotReady},
		{"reviews not required, approved", mod(func(p *github.PR) { p.ReviewDecision = ""; p.Approvals = 1 }), strict, Ready},
		{"reviews not required, approved but changes requested", mod(func(p *github.PR) { p.ReviewDecision = ""; p.Approvals = 1; p.ChangesReqs = 1 }), strict, NotReady},
		{"review required", mod(func(p *github.PR) { p.ReviewDecision = "REVIEW_REQUIRED"; p.Approvals = 1 }), strict, NotReady},
		{"approved, details not fetched", mod(func(p *github.PR) { p.Detailed = false }), strict, Unknown},
		{"unapproved, details not fetched", mod(func(p *github.PR) { p.Detailed = false; p.ReviewDecision = "" }), strict, NotReady},
		{"pending checks ignored", mod(func(p *github.PR) { p.ChecksState = "PENDING" }), ReadyRules{RequireApproval: true}, Ready},
	}
	for _, c := range cases {
		if got, why := Assess(c.pr, c.r); got != c.want {
			t.Errorf("%s: got %v (%s), want %v", c.name, got, why, c.want)
		}
	}
}
