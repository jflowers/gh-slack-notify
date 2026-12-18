package engine

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/github"
)

// strikeCfg routes nudges to a channel in another workspace (bot token,
// editable) and, for one repo, to a webhook (not editable).
const strikeCfg = baseCfg + `
[needs_maintainer]
mention_group = "S0FULLSEND"
remind_after = "24h"

[[rule]]
name = "ask the fullsend maintainers"
[rule.match]
orgs = ["fullsend-ai"]
events = ["needs_maintainer"]
[rule.then]
notify = true
route = ["work:#forum-fullsend-ai"]

[[rule]]
name = "agents goes through a webhook"
[rule.match]
repos = ["fullsend-ai/agents"]
events = ["needs_maintainer"]
[rule.then]
route = ["webhook:fullsend"]
`

func TestStrikeNudgeWhenSettled(t *testing.T) {
	h := newHarness(t, strikeCfg)
	step := func() { h.advance(time.Minute); h.cycle(Options{}) }

	h.cycle(Options{}) // first run: nothing waits yet
	a, b, c := waiting("PR_A", 1), waiting("PR_B", 2), waiting("PR_C", 3)
	hook := waiting("PR_H", 4)
	hook.Repo = "fullsend-ai/agents"
	h.gh.PRs = []github.PR{a, b, c, hook}
	step()
	if got := nudgesIn(h.sink.take()); len(got) != 4 {
		t.Fatalf("want four nudges: %v", got)
	}
	h.gh.PullN = 0
	step()
	if h.gh.PullN != 0 || len(h.sink.strikes) != 0 {
		t.Fatalf("open PRs need no lookups or strikes: %d lookups, %v", h.gh.PullN, h.sink.strikes)
	}

	// #1 merged, #2 closed, #3 drops out of the search but is still open,
	// and the webhook PR merged too.
	h.gh.PRs = nil
	h.gh.Closed = map[string]string{"fullsend-ai/fullsend#1": "MERGED", "fullsend-ai/fullsend#2": "CLOSED",
		"fullsend-ai/agents#4": "MERGED"}
	h.gh.PRs = []github.PR{}
	h.gh.Closed["fullsend-ai/fullsend#3"] = "OPEN"
	step()
	got := strings.Join(h.sink.strikes, "\n")
	if len(h.sink.strikes) != 2 || !strings.Contains(got, "PR_A") || !strings.HasSuffix(h.sink.strikes[0], " merged") ||
		!strings.Contains(got, "PR_B") || !strings.HasSuffix(h.sink.strikes[1], " closed") {
		t.Fatalf("want #1 struck as merged and #2 as closed:\n%s", got)
	}
	if !strings.Contains(got, "→work:#forum-fullsend-ai@") {
		t.Fatalf("strikes must name the route and ts: %s", got)
	}
	if h.gh.PullN != 3 {
		t.Fatalf("webhook nudges can't be edited, so need no lookup: %d lookups", h.gh.PullN)
	}

	// Done: no second edit. #3, still open, is looked at again.
	h.sink.strikes, h.gh.PullN = nil, 0
	step()
	if len(h.sink.strikes) != 0 || h.gh.PullN != 1 {
		t.Fatalf("struck nudges stay struck: %v, %d lookups", h.sink.strikes, h.gh.PullN)
	}
}

func TestStrikeRetriesWhenSlackFails(t *testing.T) {
	h := newHarness(t, strikeCfg)
	step := func() Report { h.advance(time.Minute); return h.cycle(Options{}) }
	h.cycle(Options{})
	h.gh.PRs = []github.PR{waiting("PR_A", 1)}
	step()
	h.sink.take()

	h.gh.PRs = []github.PR{}
	h.gh.Closed = map[string]string{"fullsend-ai/fullsend#1": "MERGED"}
	h.sink.strikeFail = errors.New("slack is down")
	if rep := step(); rep.SlackErr == nil || len(h.sink.strikes) != 0 {
		t.Fatalf("a failed edit should report Slack failing: %v", rep.SlackErr)
	}
	h.sink.strikeFail = nil
	h.gh.PullN = 0
	step()
	if len(h.sink.strikes) != 1 || h.gh.PullN != 0 {
		t.Fatalf("the edit should be retried without another lookup: %v, %d lookups", h.sink.strikes, h.gh.PullN)
	}

	// A message that can't be edited any more is given up, not retried.
	h2 := newHarness(t, strikeCfg)
	h2.e.Errors.Permanent = func(error) bool { return true }
	h2.cycle(Options{})
	h2.gh.PRs = []github.PR{waiting("PR_A", 1)}
	h2.advance(time.Minute)
	h2.cycle(Options{})
	h2.gh.PRs = []github.PR{}
	h2.gh.Closed = map[string]string{"fullsend-ai/fullsend#1": "MERGED"}
	h2.sink.strikeFail = errors.New("message_not_found")
	h2.advance(time.Minute)
	if rep := h2.cycle(Options{}); rep.SlackErr != nil || len(rep.Warnings) == 0 {
		t.Fatalf("a permanent failure is a warning, not an outage: %v %v", rep.SlackErr, rep.Warnings)
	}
	h2.sink.strikeFail = nil
	h2.advance(time.Minute)
	h2.cycle(Options{})
	if len(h2.sink.strikes) != 0 {
		t.Fatalf("a given-up strike must not be retried: %v", h2.sink.strikes)
	}
}
