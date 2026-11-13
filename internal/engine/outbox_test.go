package engine

import (
	"errors"
	"slices"
	"testing"
	"time"
)

var (
	errDown = errors.New("slack is down")
	errGone = errors.New("channel_not_found")
)

// newComment initializes the harness, then adds a fresh comment on o/r#1.
func newComment(h *harness, id int64) {
	h.t.Helper()
	th := h.gh.Threads["o/r#1"]
	if th == nil {
		th = myPR(1)
		h.gh.Put("o/r", th)
		h.cycle(Options{})
		h.advance(time.Minute)
	}
	th.Comments = append(th.Comments, comment(id, "bob", "hi", h.now))
	th.UpdatedAt = h.now
	h.advance(time.Minute)
}

func TestOutageKeepsEventsUntilSlackRecovers(t *testing.T) {
	h := newHarness(t, baseCfg)
	newComment(h, 5)
	h.sink.fail["dm"] = errDown
	rep := h.cycle(Options{})
	if rep.Delivered != 0 || rep.Backlog != 1 || rep.SlackErr == nil {
		t.Fatalf("want 1 queued and an error, got %+v", rep)
	}

	// Another comment arrives while Slack is still down; the first event is
	// still backing off, so nothing is tried.
	newComment(h, 6)
	rep = h.cycle(Options{})
	if rep.Backlog != 2 {
		t.Fatalf("backlog = %d, want 2", rep.Backlog)
	}

	delete(h.sink.fail, "dm")
	h.advance(MaxBackoff)
	rep = h.cycle(Options{})
	if got := h.sink.take(); !eq(got, "comment:5", "comment:6") {
		t.Fatalf("after recovery got %v, want both in order", got)
	}
	if rep.Backlog != 0 {
		t.Fatalf("backlog = %d after recovery", rep.Backlog)
	}
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := h.sink.take(); len(got) != 0 {
		t.Fatalf("redelivered: %v", got)
	}
}

func TestPartialRoutesRetryOnlyWhatFailed(t *testing.T) {
	h := newHarness(t, baseCfg+`
[defaults]
route = ["dm", "#team"]
`)
	h.e.Errors.Permanent = func(err error) bool { return errors.Is(err, errGone) }
	newComment(h, 5)
	h.sink.fail["#team"] = errDown
	h.cycle(Options{})
	if !slices.Equal(h.sink.routes, []string{"comment:5→dm"}) {
		t.Fatalf("first try: %v", h.sink.routes)
	}
	h.sink.take()

	delete(h.sink.fail, "#team")
	h.advance(MaxBackoff)
	h.cycle(Options{})
	if !slices.Equal(h.sink.routes, []string{"comment:5→#team"}) {
		t.Fatalf("retry should only hit #team: %v", h.sink.routes)
	}
}

func TestPermanentErrorDropsOnlyThatRoute(t *testing.T) {
	h := newHarness(t, baseCfg+`
[defaults]
route = ["#gone", "dm"]
`)
	h.e.Errors.Permanent = func(err error) bool { return errors.Is(err, errGone) }
	newComment(h, 5)
	h.sink.fail["#gone"] = errGone
	rep := h.cycle(Options{})
	if !slices.Equal(h.sink.routes, []string{"comment:5→dm"}) || rep.Backlog != 0 || len(rep.Warnings) == 0 {
		t.Fatalf("routes %v, report %+v", h.sink.routes, rep)
	}
}

func TestGiveUpAfterMaxAge(t *testing.T) {
	h := newHarness(t, baseCfg)
	newComment(h, 5)
	h.sink.fail["dm"] = errDown
	h.cycle(Options{})
	h.advance(MaxDeliveryAge + time.Hour)
	rep := h.cycle(Options{})
	if rep.Backlog != 0 {
		t.Fatalf("backlog = %d, want the stale event dropped", rep.Backlog)
	}
	delete(h.sink.fail, "dm")
	h.advance(MaxBackoff)
	h.cycle(Options{})
	if got := h.sink.take(); len(got) != 0 {
		t.Fatalf("dropped event was sent later: %v", got)
	}
}

func TestRetryAfterIsHonored(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.e.Errors.RetryAfter = func(error) time.Duration { return time.Hour }
	newComment(h, 5)
	h.sink.fail["dm"] = errDown
	h.cycle(Options{})
	delete(h.sink.fail, "dm")
	h.advance(30 * time.Minute)
	h.cycle(Options{})
	if got := h.sink.take(); len(got) != 0 {
		t.Fatalf("sent before Retry-After elapsed: %v", got)
	}
	h.advance(31 * time.Minute)
	h.cycle(Options{})
	if got := h.sink.take(); !eq(got, "comment:5") {
		t.Fatalf("got %v after Retry-After", got)
	}
}

func TestBackoff(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, MaxBackoff, MaxBackoff}
	for i, w := range want {
		if got := backoff(i); got != w {
			t.Errorf("backoff(%d) = %v, want %v", i, got, w)
		}
	}
}
