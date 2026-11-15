package engine

import (
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/github"
)

func merge(id string, n int, by string, at time.Time) github.MergedPR {
	return github.MergedPR{ID: id, Repo: "o/r", Number: n, Title: "PR", URL: "u", Author: "jflowers", MergedBy: by, MergedAt: at}
}

func TestMerged(t *testing.T) {
	h := newHarness(t, baseCfg)
	step := func() []string { h.advance(time.Minute); h.cycle(Options{}); return h.sink.take() }

	h.gh.Merges = []github.MergedPR{merge("PR_1", 1, "alice", t0.Add(-time.Hour))}
	h.cycle(Options{})
	if got := h.sink.take(); len(got) != 0 || len(h.gh.MergedSince) != 0 {
		t.Fatalf("the first run only sets the watermark: sent %v, searched %v", got, h.gh.MergedSince)
	}

	h.gh.Merges = append(h.gh.Merges, merge("PR_2", 2, "bob", h.now.Add(30*time.Second)))
	if got := step(); len(got) != 1 || got[0] != "merged:PR_2" {
		t.Fatalf("a new merge should fire once: %v", got)
	}
	if !h.gh.MergedSince[0].Equal(t0) {
		t.Fatalf("the overlap must not reach back before the feature started: %v", h.gh.MergedSince[0])
	}
	if got := step(); len(got) != 0 {
		t.Fatalf("a merge seen in the overlap must not refire: %v", got)
	}
	h.advance(2 * time.Hour)
	step()
	prev := h.now
	if got := step(); len(got) != 0 || !last(h.gh.MergedSince).Equal(prev.Add(-MergedOverlap)) {
		t.Fatalf("later searches reach back MergedOverlap before the last poll: %v %v", got, last(h.gh.MergedSince))
	}

	// A merge the search index only shows late, but inside the overlap.
	h.gh.Merges = append(h.gh.Merges, merge("PR_3", 3, "carol", h.now.Add(-20*time.Minute)))
	if got := step(); len(got) != 1 || got[0] != "merged:PR_3" {
		t.Fatalf("a late-indexed merge should still fire: %v", got)
	}

	// My own merges are my own actions.
	h.gh.Merges = append(h.gh.Merges, merge("PR_4", 4, "JFlowers", h.now))
	if got := step(); len(got) != 0 {
		t.Fatalf("a merge I did myself should be dropped (ignore_self): %v", got)
	}

	// …unless GitHub made it later, through auto-merge or a merge queue I
	// turned on (and so credits to me).
	for i, via := range []string{github.ViaAutoMerge, github.ViaMergeQueue} {
		m := merge("PR_A"+itoa64(int64(i)), 10+i, "jflowers", h.now)
		m.Via = via
		h.gh.Merges = append(h.gh.Merges, m)
		h.advance(time.Minute)
		rep := h.cycle(Options{})
		h.sink.take()
		if len(rep.Outcomes) != 1 || !rep.Outcomes[0].Decision.Notify {
			t.Fatalf("%s: a deferred merge I turned on should notify: %+v", via, rep.Outcomes)
		}
		if e := rep.Outcomes[0].Event; e.Actor != "" || e.MergedVia != via {
			t.Fatalf("%s: event should read \"was merged (%s)\", not \"@me merged\": %+v", via, via, e)
		}
	}

	// Someone else's auto-merge keeps their name.
	m := merge("PR_5", 5, "alice", h.now)
	m.Via = github.ViaAutoMerge
	h.gh.Merges = append(h.gh.Merges, m)
	h.advance(time.Minute)
	if rep := h.cycle(Options{}); len(rep.Outcomes) != 1 || rep.Outcomes[0].Event.Actor != "alice" {
		t.Fatalf("someone else's auto-merge: %+v", rep.Outcomes)
	}
}

func TestMergedKeepsWatermarkOnError(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.cycle(Options{})
	h.advance(time.Hour)
	h.gh.Errs["merged"] = errTest
	if rep := h.cycle(Options{}); !rep.SourceFailed {
		t.Fatal("a failed search should mark the source failed")
	}
	delete(h.gh.Errs, "merged")
	h.gh.Merges = []github.MergedPR{merge("PR_1", 1, "alice", t0.Add(time.Minute))}
	h.advance(5 * time.Hour)
	h.cycle(Options{})
	if got := h.sink.take(); len(got) != 1 {
		t.Fatalf("a merge during a failed poll must not be lost: %v", got)
	}
}

func TestMergedSelfWhenNotIgnored(t *testing.T) {
	h := newHarness(t, baseCfg+`
[defaults]
ignore_self = false
`)
	h.cycle(Options{})
	h.gh.Merges = []github.MergedPR{merge("PR_1", 1, "jflowers", h.now)}
	h.advance(time.Minute)
	rep := h.cycle(Options{})
	if len(rep.Outcomes) != 1 {
		t.Fatalf("with ignore_self = false, my own merge counts: %+v", rep.Outcomes)
	}
	e := rep.Outcomes[0].Event
	if e.Type != event.Merged || e.Actor != "" || e.ThreadAuthor != "jflowers" || e.Kind != event.PR || e.Ref() != "o/r#1" {
		t.Fatalf("event: %+v", e)
	}
}

func TestMergedSkippedWhenNeverSent(t *testing.T) {
	h := newHarness(t, baseCfg+`
[defaults]
events = ["mention"]
`)
	h.cycle(Options{})
	h.advance(time.Minute)
	h.cycle(Options{})
	if len(h.gh.MergedSince) != 0 {
		t.Fatal("merges can't be sent under this config, so they shouldn't be searched")
	}
}

func TestMergedBackfill(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.gh.Merges = []github.MergedPR{
		merge("PR_1", 1, "alice", t0.Add(-2*time.Hour)),
		merge("PR_2", 2, "bob", t0.Add(-48*time.Hour)),
	}
	rep := h.cycle(Options{Backfill: 24 * time.Hour, DryRun: true})
	if len(rep.Outcomes) != 1 || rep.Outcomes[0].Event.ID != "merged:PR_1" {
		t.Fatalf("backfill should surface only the merge inside the window: %+v", rep.Outcomes)
	}
}

func last(ts []time.Time) time.Time { return ts[len(ts)-1] }

func TestMergedIncludeSelf(t *testing.T) {
	h := newHarness(t, baseCfg+`
[merged]
include_self = true
`)
	h.cycle(Options{})
	h.gh.Merges = []github.MergedPR{merge("PR_1", 1, "JFlowers", h.now), merge("PR_2", 2, "alice", h.now)}
	h.advance(time.Minute)
	rep := h.cycle(Options{})
	if len(rep.Outcomes) != 2 {
		t.Fatalf("include_self should keep merges credited to me: %+v", rep.Outcomes)
	}
	for _, o := range rep.Outcomes {
		want := "alice"
		if o.Event.Number == 1 {
			want = "" // "was merged", not "@me merged"
		}
		if o.Event.Actor != want || !o.Decision.Notify {
			t.Errorf("%s: actor %q, want %q; notify %v", o.Event.Ref(), o.Event.Actor, want, o.Decision.Notify)
		}
	}
}
