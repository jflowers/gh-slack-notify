package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/github"
	"github.com/jflowers/gh-slack-notify/internal/state"
)

// ask files a nudge request as the nudge command does and returns its id.
func (h *harness) ask(ref string) int64 {
	h.t.Helper()
	id, err := h.e.DB.AddNudgeRequest(context.Background(), ref, h.now)
	if err != nil {
		h.t.Fatal(err)
	}
	return id
}

func (h *harness) request(id int64) state.NudgeRequest {
	h.t.Helper()
	r, err := h.e.DB.NudgeRequest(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}

func (h *harness) handle() {
	h.t.Helper()
	if err := h.e.HandleNudgeRequests(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func TestNudgeByHand(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	p := waiting("PR_1", 7)
	p.RequiredChecksState = "PENDING" // not ready: by hand, it goes anyway
	h.gh.PRs = []github.PR{p}
	h.cycle(Options{}) // first run: remembers, stays quiet
	if got := nudgesIn(h.sink.take()); len(got) != 0 {
		t.Fatalf("no automatic nudge: %v", got)
	}

	h.advance(time.Minute)
	id := h.ask("fullsend-ai/fullsend#7")
	if again := h.ask("Fullsend-AI/fullsend#7"); again != id {
		t.Fatalf("an open request for the same PR is reused: %d, %d", id, again)
	}
	if r := h.request(id); r.State != state.ReqOpen {
		t.Fatalf("waits for the daemon: %+v", r)
	}
	h.handle()
	got := h.sink.got
	if len(got) != 1 || !strings.HasSuffix(got[0].ID, ":hand") || got[0].Ping == "" || got[0].AuthorPing == "" {
		t.Fatalf("one nudge, pings and all: %+v", got)
	}
	if !eq(h.sink.routes, got[0].ID+"→webhook:fullsend") {
		t.Fatalf("routed as the rules say: %v", h.sink.routes)
	}
	h.sink.take()
	r := h.request(id)
	if r.State != state.ReqSent || !r.SentAt.Equal(h.now) || !eq(r.Routes, "webhook:fullsend") {
		t.Fatalf("sent: %+v", r)
	}

	hist, err := h.e.DB.NudgeHistory(context.Background(), "fullsend-ai/fullsend#7")
	if err != nil {
		t.Fatal(err)
	}
	if !hist.Last.Equal(h.now) || !hist.LastByHand || hist.Count != 1 || !eq(hist.LastRoutes, "webhook:fullsend") ||
		!hist.Clock.Equal(h.now) || hist.Requested || hist.Queued {
		t.Fatalf("history: %+v", hist)
	}

	// It resets the reminder: ready now, the PR isn't nudged again
	// until remind_after has passed since the nudge by hand.
	p.RequiredChecksState = "SUCCESS"
	h.gh.PRs = []github.PR{p}
	h.advance(23 * time.Hour)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 0 {
		t.Fatalf("the nudge by hand counts toward remind_after: %v", got)
	}
	h.advance(time.Hour)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 1 {
		t.Fatalf("the automatic reminder a day after the nudge by hand: %v", got)
	}
	hist, _ = h.e.DB.NudgeHistory(context.Background(), "fullsend-ai/fullsend#7")
	if hist.Count != 2 || hist.LastByHand {
		t.Fatalf("the automatic one is now the last: %+v", hist)
	}
}

func TestNudgeByHandIgnoresQuietHours(t *testing.T) {
	h := newHarness(t, nudgeCfg+`
[defaults.quiet_hours]
start = "22:00"
end = "07:00"
tz = "UTC"
mode = "digest"
`)
	h.at(23, 0)
	h.gh.PRs = []github.PR{waiting("PR_1", 7)}
	id := h.ask("fullsend-ai/fullsend#7")
	h.handle()
	if got := nudgesIn(h.sink.take()); len(got) != 1 || len(h.sink.digests) != 0 {
		t.Fatalf("you asked: it goes at night, not in a digest: %v %v", got, h.sink.digests)
	}
	if r := h.request(id); r.State != state.ReqSent {
		t.Fatalf("sent: %+v", r)
	}
}

func TestNudgeByHandRefusals(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	draft := waiting("PR_D", 2)
	draft.Draft = true
	merged := waiting("PR_M", 3)
	mine := waiting("PR_J", 4)
	mine.Repo = "jflowers/gh-hud"
	h.gh.PRs = []github.PR{draft, merged, mine}
	h.gh.Closed = map[string]string{"fullsend-ai/fullsend#3": "MERGED"}

	cases := map[string]string{
		"fullsend-ai/fullsend#2": "is a draft",
		"fullsend-ai/fullsend#3": "already merged",
		"fullsend-ai/fullsend#9": "isn't a pull request",
		"jflowers/gh-hud#4":      "jflowers/gh-hud",
		"nonsense":               "not owner/name#N",
	}
	ids := map[string]int64{}
	for ref := range cases {
		ids[ref] = h.ask(ref)
	}
	h.handle()
	if got := h.sink.take(); len(got) != 0 {
		t.Fatalf("nothing sent: %v", got)
	}
	for ref, want := range cases {
		r := h.request(ids[ref])
		if r.State != state.ReqFailed || !strings.Contains(r.Error, want) {
			t.Errorf("%s: want failed, %q: %+v", ref, want, r)
		}
	}

	// A request the daemon gets to too late is dropped, not sent.
	h.gh.PRs = []github.PR{waiting("PR_1", 7)}
	id := h.ask("fullsend-ai/fullsend#7")
	h.advance(NudgeRequestTTL + time.Second)
	h.handle()
	if r := h.request(id); r.State != state.ReqFailed || len(h.sink.take()) != 0 {
		t.Fatalf("expired: %+v", r)
	}

	// GitHub failing fails the request; you can ask again.
	h.gh.Errs["pull_request"] = errors.New("502")
	id = h.ask("fullsend-ai/fullsend#7")
	h.handle()
	if r := h.request(id); r.State != state.ReqFailed || !strings.Contains(r.Error, "502") {
		t.Fatalf("GitHub down: %+v", r)
	}
}

func TestNudgeByHandSlackDown(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	h.gh.PRs = []github.PR{waiting("PR_1", 7)}
	h.sink.fail["webhook:fullsend"] = errors.New("503")
	id := h.ask("fullsend-ai/fullsend#7")
	h.handle()
	r := h.request(id)
	if r.State != state.ReqQueued || !strings.Contains(r.Error, "503") {
		t.Fatalf("queued while Slack fails: %+v", r)
	}
	hist, _ := h.e.DB.NudgeHistory(context.Background(), "fullsend-ai/fullsend#7")
	if !hist.Queued || hist.Count != 0 {
		t.Fatalf("history shows it queued: %+v", hist)
	}
	delete(h.sink.fail, "webhook:fullsend")
	h.advance(time.Minute)
	h.cycle(Options{}) // the outbox retries it
	if r := h.request(id); r.State != state.ReqSent {
		t.Fatalf("sent on retry: %+v", r)
	}
}

func TestRunHandlesRequestsWhileIdle(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	h.gh.PRs = []github.PR{waiting("PR_1", 7)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	var id int64
	err := h.e.Run(ctx, RunHooks{
		Requests: 3 * time.Second,
		Sleep: func(_ context.Context, d time.Duration, _ <-chan struct{}) bool {
			waits = append(waits, d)
			h.advance(d)
			switch len(waits) {
			case 2:
				id = h.ask("fullsend-ai/fullsend#7")
			case 21: // the poll interval's minute, in 3 s naps, then the next cycle's first
				cancel()
			}
			return false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r := h.request(id); r.State != state.ReqSent {
		t.Fatalf("handled between polls: %+v", r)
	}
	for i, d := range waits {
		if d != 3*time.Second {
			t.Fatalf("nap %d is %v: %v", i, d, waits)
		}
	}
}
