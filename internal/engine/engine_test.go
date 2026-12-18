package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/config"
	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/fake"
	"github.com/jflowers/gh-slack-notify/internal/github"
	"github.com/jflowers/gh-slack-notify/internal/state"
)

// sink records deliveries. fail[route] makes that route return an error.
type sink struct {
	got     []event.Event
	routes  []string
	threads []string   // "event→thread ts" for each threaded post
	digests [][]string // event IDs of each digest
	fail    map[string]error
	n       int

	strikes    []string // "event→route@ts outcome" for each strike
	strikeFail error
}

func (s *sink) Strike(_ context.Context, e event.Event, outcome, route, channel, ts string) error {
	if s.strikeFail != nil {
		return s.strikeFail
	}
	s.strikes = append(s.strikes, e.ID+"→"+route+"@"+ts+" "+outcome)
	return nil
}

func (s *sink) post() string { s.n++; return fmt.Sprintf("%d.0", s.n) }

func (s *sink) Deliver(_ context.Context, e event.Event, route string, th Thread) (string, string, error) {
	if err := s.fail[route]; err != nil {
		return "", "", err
	}
	s.got = append(s.got, e)
	s.routes = append(s.routes, e.ID+"→"+route)
	if th.TS != "" {
		s.threads = append(s.threads, e.ID+"→"+th.TS)
	}
	return "C1", s.post(), nil
}

func (s *sink) DeliverDigest(_ context.Context, route string, evs []event.Event) (string, string, error) {
	if err := s.fail[route]; err != nil {
		return "", "", err
	}
	var ids []string
	for _, e := range evs {
		ids = append(ids, e.ID)
	}
	s.digests = append(s.digests, ids)
	return "C1", s.post(), nil
}

func (s *sink) take() []string {
	var ids []string
	for _, e := range s.got {
		ids = append(ids, e.ID)
	}
	s.got, s.routes = nil, nil
	return ids
}

type harness struct {
	t    *testing.T
	gh   *fake.GitHub
	sink *sink
	now  time.Time
	e    *Engine
}

var t0 = time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

func newHarness(t *testing.T, cfgText string) *harness {
	t.Helper()
	cfg, err := config.Parse(cfgText)
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	h := &harness{t: t, gh: fake.New(), sink: &sink{fail: map[string]error{}}, now: t0}
	h.e = &Engine{Config: cfg, GitHub: h.gh, DB: db, Sink: h.sink, Now: func() time.Time { return h.now }}
	return h
}

func (h *harness) cycle(opts Options) Report {
	h.t.Helper()
	rep, err := h.e.Cycle(context.Background(), opts)
	if err != nil {
		h.t.Fatal(err)
	}
	return rep
}

func (h *harness) advance(d time.Duration) { h.now = h.now.Add(d) }

func eq(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

const baseCfg = `[github]
user = "jflowers"
`

func myPR(n int) *fake.Thread {
	return &fake.Thread{Issue: github.Issue{ID: int64(n), Number: n, Title: "PR", User: github.User{Login: "jflowers"},
		CreatedAt: t0.Add(-time.Hour), PullRequest: &struct{}{}, State: "open"}}
}

func comment(id int64, login, body string, at time.Time) github.Comment {
	return github.Comment{ID: id, Body: body, User: github.User{Login: login}, CreatedAt: at}
}

func TestNoBackfillThenNewActivity(t *testing.T) {
	h := newHarness(t, baseCfg)
	th := myPR(1)
	th.Comments = []github.Comment{comment(1, "bob", "old comment", t0.Add(-10*time.Minute))}
	th.UpdatedAt = t0.Add(-10 * time.Minute)
	h.gh.Put("o/r", th)

	h.cycle(Options{})
	if got := h.sink.take(); len(got) != 0 {
		t.Fatalf("first run must not backfill, got %v", got)
	}

	h.advance(time.Minute)
	th.Comments = append(th.Comments, comment(2, "bob", "new comment", h.now))
	th.UpdatedAt = h.now
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := h.sink.take(); !eq(got, "comment:2") {
		t.Fatalf("got %v, want [comment:2]", got)
	}

	// Nothing new: the overlap window re-reads comment 2, but dedupe drops it.
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := h.sink.take(); len(got) != 0 {
		t.Fatalf("duplicate delivery: %v", got)
	}
}

func TestBackfill(t *testing.T) {
	h := newHarness(t, baseCfg)
	th := myPR(1)
	th.Comments = []github.Comment{
		comment(1, "bob", "within a day", t0.Add(-3*time.Hour)),
		comment(2, "bob", "too old", t0.Add(-48*time.Hour)),
	}
	th.UpdatedAt = t0.Add(-3 * time.Hour)
	h.gh.Put("o/r", th)
	h.gh.PRs = []github.PR{{ID: "PR_1", Repo: "o/r", Number: 1, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ReviewDecision: "APPROVED"}}

	h.cycle(Options{Backfill: 24 * time.Hour})
	got := h.sink.take()
	if len(got) != 2 || got[0] != "comment:1" || got[1][:6] != "ready:" {
		t.Fatalf("backfill should see the recent comment and the already-ready PR, got %v", got)
	}
}

func TestReadyTransitions(t *testing.T) {
	h := newHarness(t, baseCfg)
	p := github.PR{ID: "PR_1", Repo: "o/r", Number: 1, Mergeable: "MERGEABLE", MergeStateStatus: "BLOCKED"}
	set := func(state, decision string) {
		p.MergeStateStatus, p.ReviewDecision = state, decision
		h.gh.PRs = []github.PR{p}
	}
	step := func() []string { h.advance(time.Minute); h.cycle(Options{}); return h.sink.take() }

	set("CLEAN", "APPROVED")
	if got := step(); len(got) != 0 {
		t.Fatalf("already ready on the very first run should stay quiet: %v", got)
	}
	set("BLOCKED", "")
	if got := step(); len(got) != 0 {
		t.Fatalf("not ready: %v", got)
	}
	set("UNKNOWN", "APPROVED")
	if got := step(); len(got) != 0 {
		t.Fatalf("unknown is no change: %v", got)
	}
	set("CLEAN", "APPROVED")
	if got := step(); len(got) != 1 {
		t.Fatalf("transition to ready should fire once: %v", got)
	}
	if got := step(); len(got) != 0 {
		t.Fatalf("staying ready must not refire: %v", got)
	}
	set("BEHIND", "APPROVED")
	step()
	set("CLEAN", "APPROVED")
	if got := step(); len(got) != 1 {
		t.Fatalf("re-armed transition should fire again: %v", got)
	}

	// A PR first seen after the first run that is already ready fires.
	h.gh.PRs = append(h.gh.PRs, github.PR{ID: "PR_2", Repo: "o/r", Number: 2, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ReviewDecision: "APPROVED"})
	if got := step(); len(got) != 1 {
		t.Fatalf("new ready PR should fire: %v", got)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	h := newHarness(t, baseCfg)
	th := myPR(1)
	h.gh.Put("o/r", th)
	h.cycle(Options{}) // initialize

	h.advance(time.Minute)
	th.Comments = []github.Comment{comment(5, "bob", "hi", h.now)}
	th.UpdatedAt = h.now
	h.advance(time.Minute)

	h.e.Sink = nil
	rep := h.cycle(Options{DryRun: true})
	if len(rep.Outcomes) != 1 || !rep.Outcomes[0].Decision.Notify {
		t.Fatalf("dry run should report the comment: %+v", rep.Outcomes)
	}
	h.e.Sink = h.sink
	h.cycle(Options{})
	if got := h.sink.take(); !eq(got, "comment:5") {
		t.Fatalf("after a dry run the real run must still deliver, got %v", got)
	}
}

func TestMutedEventsAreRecordedNotDelivered(t *testing.T) {
	h := newHarness(t, baseCfg+`
[[rule]]
[rule.match]
repos = ["o/r"]
[rule.then]
notify = false
`)
	th := myPR(1)
	h.gh.Put("o/r", th)
	h.cycle(Options{})
	h.advance(time.Minute)
	th.Comments = []github.Comment{comment(5, "bob", "hi", h.now)}
	th.UpdatedAt = h.now
	h.advance(time.Minute)
	rep := h.cycle(Options{})
	if len(rep.Outcomes) != 1 || rep.Outcomes[0].Decision.Notify {
		t.Fatalf("want one muted outcome, got %+v", rep.Outcomes)
	}
	if got := h.sink.take(); len(got) != 0 {
		t.Fatalf("muted event delivered: %v", got)
	}
}

func TestThreadErrorRetriesNextCycle(t *testing.T) {
	h := newHarness(t, baseCfg)
	th := myPR(1)
	h.gh.Put("o/r", th)
	h.cycle(Options{})

	h.advance(time.Minute)
	th.Comments = []github.Comment{comment(5, "bob", "hi", h.now)}
	th.UpdatedAt = h.now
	h.advance(time.Minute)
	h.gh.Errs["o/r#1"] = errors.New("boom")
	rep := h.cycle(Options{})
	if len(rep.Warnings) == 0 || len(h.sink.take()) != 0 {
		t.Fatalf("expected a warning and no delivery: %+v", rep)
	}

	// Long outage: more than the overlap window passes before it recovers.
	h.advance(30 * time.Minute)
	delete(h.gh.Errs, "o/r#1")
	h.cycle(Options{})
	if got := h.sink.take(); !eq(got, "comment:5") {
		t.Fatalf("the comment must be delivered after recovery, got %v", got)
	}
}

func TestSelfIsIgnored(t *testing.T) {
	h := newHarness(t, baseCfg)
	th := myPR(1)
	h.gh.Put("o/r", th)
	h.cycle(Options{})
	h.advance(time.Minute)
	th.Comments = []github.Comment{comment(5, "jflowers", "note to self @jflowers", h.now)}
	th.UpdatedAt = h.now
	h.advance(time.Minute)
	if rep := h.cycle(Options{}); len(rep.Outcomes) != 0 {
		t.Fatalf("own comments should produce no events: %+v", rep.Outcomes)
	}
}
