package engine

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/github"
)

func rr(id string, n int, by string, at time.Time) github.ReviewRequest {
	return github.ReviewRequest{ID: id, Repo: "o/r", Number: n, Title: "PR", URL: "u", Author: "alice", Requester: by, RequestedAt: at}
}

func TestReviewRequests(t *testing.T) {
	h := newHarness(t, baseCfg)
	step := func() []string { h.advance(time.Minute); h.cycle(Options{}); return h.sink.take() }

	h.gh.ReviewReqs = []github.ReviewRequest{rr("PR_1", 1, "alice", t0.Add(-time.Hour))}
	h.cycle(Options{})
	if got := h.sink.take(); len(got) != 0 {
		t.Fatalf("requests already pending when the feature starts must stay quiet: %v", got)
	}

	h.gh.ReviewReqs = append(h.gh.ReviewReqs, rr("PR_2", 2, "bob", h.now.Add(30*time.Second)))
	got := step()
	if len(got) != 1 || got[0] != "review_requested:PR_2:"+itoa64(h.now.Add(-30*time.Second).Unix()) {
		t.Fatalf("a new request should fire once: %v", got)
	}
	if got := step(); len(got) != 0 {
		t.Fatalf("a still-pending request must not refire: %v", got)
	}

	// I review PR_1 (GitHub drops me from its requested reviewers), then
	// alice asks again.
	h.gh.ReviewReqs = h.gh.ReviewReqs[1:]
	if got := step(); len(got) != 0 {
		t.Fatalf("a request going away is silent: %v", got)
	}
	h.gh.ReviewReqs = append(h.gh.ReviewReqs, rr("PR_1", 1, "alice", h.now))
	if got := step(); len(got) != 1 {
		t.Fatalf("a re-request should fire: %v", got)
	}

	// Asked again while still pending (a newer request event).
	h.gh.ReviewReqs[0].RequestedAt = h.now
	if got := step(); len(got) != 1 {
		t.Fatalf("a newer request while pending should fire: %v", got)
	}
}

func TestReviewRequestEventShape(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.cycle(Options{})
	r := rr("PR_3", 3, "carol", h.now)
	r.Team, r.Draft = "o/core", true
	h.gh.ReviewReqs = []github.ReviewRequest{r}
	h.advance(time.Minute)
	rep := h.cycle(Options{})
	if len(rep.Outcomes) != 1 {
		t.Fatalf("outcomes: %+v", rep.Outcomes)
	}
	e := rep.Outcomes[0].Event
	if e.Type != event.ReviewRequested || e.Actor != "carol" || e.ThreadAuthor != "alice" || e.Team != "o/core" || !e.Draft || e.Kind != event.PR {
		t.Fatalf("event: %+v", e)
	}
}

func TestReviewRequestsSkippedWhenNeverSent(t *testing.T) {
	h := newHarness(t, baseCfg+`
[defaults]
events = ["mention"]
`)
	h.gh.ReviewReqs = []github.ReviewRequest{rr("PR_1", 1, "alice", t0)}
	h.gh.Errs["review_requests"] = errTest
	if rep := h.cycle(Options{}); rep.SourceFailed {
		t.Fatal("review requests can't be sent under this config, so they shouldn't be fetched")
	}
}

func TestReviewRequestsBackfill(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.gh.ReviewReqs = []github.ReviewRequest{
		rr("PR_1", 1, "alice", t0.Add(-2*time.Hour)),
		rr("PR_2", 2, "bob", t0.Add(-48*time.Hour)),
	}
	rep := h.cycle(Options{Backfill: 24 * time.Hour, DryRun: true})
	var ids []string
	for _, o := range rep.Outcomes {
		ids = append(ids, o.Event.ID)
	}
	if len(ids) != 1 || ids[0][:20] != "review_requested:PR_" || ids[0][20] != '1' {
		t.Fatalf("backfill should surface only the request inside the window: %v", ids)
	}
}

var errTest = errors.New("boom")

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
