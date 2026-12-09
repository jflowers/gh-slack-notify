package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/config"
	"github.com/jflowers/gh-slack-notify/internal/github"
)

const nudgeCfg = baseCfg + `
[needs_maintainer]
mention_group = "S0FULLSEND"
mention_name = "fullsend-maintainers"
author_slack_id = "U0JAYFLOW"
remind_after = "24h"

[[rule]]
name = "ask the fullsend maintainers"
[rule.match]
orgs = ["fullsend-ai"]
events = ["needs_maintainer"]
[rule.then]
notify = true
route = ["webhook:fullsend"]
`

func waiting(id string, n int) github.PR {
	return github.PR{ID: id, Repo: "fullsend-ai/fullsend", Number: n, Title: "Add a thing",
		Mergeable: "MERGEABLE", MergeStateStatus: "BLOCKED", ReviewDecision: "REVIEW_REQUIRED", RequiredChecksState: "SUCCESS"}
}

func nudgesIn(ids []string) []string {
	var out []string
	for _, id := range ids {
		if strings.HasPrefix(id, "needs_maintainer:") {
			out = append(out, id)
		}
	}
	return out
}

func TestNeedsMaintainer(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	step := func(d time.Duration) []string { h.advance(d); h.cycle(Options{}); return nudgesIn(h.sink.take()) }

	old := waiting("PR_OLD", 1)
	h.gh.PRs = []github.PR{old}
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 0 {
		t.Fatalf("a PR already waiting on the very first run stays quiet: %v", got)
	}

	p := waiting("PR_1", 2)
	p.RequiredChecksState = "PENDING"
	h.gh.PRs = []github.PR{old, p}
	if got := step(time.Minute); len(got) != 0 {
		t.Fatalf("checks still running: %v", got)
	}
	p.RequiredChecksState = "SUCCESS"
	h.gh.PRs = []github.PR{old, p}
	if got := step(time.Minute); len(got) != 1 || !strings.HasPrefix(got[0], "needs_maintainer:PR_1:") {
		t.Fatalf("green and blocked only on review should nudge once: %v", got)
	}
	if got := step(time.Minute); len(got) != 0 {
		t.Fatalf("still waiting must not re-nudge right away: %v", got)
	}

	// A new push sends it back through CI; turning green again within
	// remind_after doesn't nudge twice.
	p.RequiredChecksState = "PENDING"
	h.gh.PRs = []github.PR{old, p}
	step(time.Minute)
	p.RequiredChecksState = "SUCCESS"
	h.gh.PRs = []github.PR{old, p}
	if got := step(time.Minute); len(got) != 0 {
		t.Fatalf("re-entering within remind_after must not re-nudge: %v", got)
	}

	// After remind_after, a gentle reminder for both still-waiting PRs.
	if got := step(24 * time.Hour); len(got) != 2 {
		t.Fatalf("reminder after remind_after: %v", got)
	}

	// Approved: no more nudges, ever.
	p.ReviewDecision, p.MergeStateStatus = "APPROVED", "CLEAN"
	h.gh.PRs = []github.PR{p}
	if got := step(25 * time.Hour); len(got) != 0 {
		t.Fatalf("approved PRs are not nudged: %v", got)
	}

	// Other orgs aren't routed to the channel (needs_maintainer is opt-in).
	h.gh.PRs = []github.PR{{ID: "PR_X", Repo: "else/where", Number: 9, Mergeable: "MERGEABLE",
		MergeStateStatus: "BLOCKED", ReviewDecision: "REVIEW_REQUIRED"}}
	if got := step(time.Minute); len(got) != 0 {
		t.Fatalf("needs_maintainer outside the rule should be muted: %v", got)
	}
}

func TestNeedsMaintainerRoutesAndPings(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	h.cycle(Options{}) // first run
	h.gh.PRs = []github.PR{waiting("PR_1", 2)}
	h.advance(time.Minute)
	h.cycle(Options{})
	var got []string
	for _, r := range h.sink.routes {
		if strings.HasPrefix(r, "needs_maintainer:") {
			got = append(got, r[strings.LastIndex(r, "→"):])
		}
	}
	if len(got) != 1 || got[0] != "→webhook:fullsend" {
		t.Fatalf("want one nudge to webhook:fullsend, got %v (%v)", got, h.sink.routes)
	}
	for _, e := range h.sink.got {
		if e.Type == "needs_maintainer" && (e.Ping != "<!subteam^S0FULLSEND|@fullsend-maintainers>" || e.AuthorPing != "<@U0JAYFLOW>") {
			t.Fatalf("ping = %q, author = %q", e.Ping, e.AuthorPing)
		}
	}
}

func TestNeedsMaintainerOffByDefault(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.cycle(Options{})
	h.gh.PRs = []github.PR{waiting("PR_1", 2)}
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 0 {
		t.Fatalf("needs_maintainer must be opt-in: %v", got)
	}
}

func TestNeedsMaintainerEnabledLater(t *testing.T) {
	// The notifier has been running for a while without the feature.
	h := newHarness(t, baseCfg)
	h.gh.PRs = []github.PR{waiting("PR_OLD", 1)}
	h.cycle(Options{})
	h.advance(time.Hour)
	h.cycle(Options{})
	h.sink.take()

	cfg, err := config.Parse(nudgeCfg)
	if err != nil {
		t.Fatal(err)
	}
	h.e.Config = cfg
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 0 {
		t.Fatalf("turning the feature on must not nudge PRs already waiting: %v", got)
	}
	h.gh.PRs = append(h.gh.PRs, waiting("PR_NEW", 2))
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 1 || !strings.Contains(got[0], "PR_NEW") {
		t.Fatalf("a PR that starts waiting afterwards is nudged: %v", got)
	}
	h.advance(24 * time.Hour)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 2 {
		t.Fatalf("both get the reminder after remind_after: %v", got)
	}
}

func TestNeedsMaintainerWaitsOutQuietHours(t *testing.T) {
	h := newHarness(t, nudgeCfg+`
[defaults.quiet_hours]
start = "22:00"
end = "07:00"
tz = "UTC"
mode = "digest"
`)
	h.at(12, 0)
	h.cycle(Options{}) // first run
	h.at(23, 0)
	h.gh.PRs = []github.PR{waiting("PR_1", 2)}
	h.cycle(Options{})
	h.at(23, 30)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 0 {
		t.Fatalf("no nudge during quiet hours: %v", got)
	}
	h.now = h.now.Add(7*time.Hour + 31*time.Minute) // 07:01 the next day
	rep := h.cycle(Options{})
	got := nudgesIn(h.sink.take())
	if len(got) != 1 || rep.Held != 0 || len(h.sink.digests) != 0 {
		t.Fatalf("one plain nudge when quiet hours end, no digest: %v held=%d digests=%v", got, rep.Held, h.sink.digests)
	}

	// The reminder is due 24h later, at 07:01: daytime, so it goes out.
	h.advance(24 * time.Hour)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 1 {
		t.Fatalf("daytime reminder: %v", got)
	}

	// A reminder that comes due at night waits for the morning too.
	h.gh.PRs = []github.PR{waiting("PR_1", 2), waiting("PR_2", 3)}
	h.now = time.Date(h.now.Year(), h.now.Month(), h.now.Day(), 21, 0, 0, 0, time.UTC)
	h.cycle(Options{}) // PR_2 nudged at 21:00
	if got := nudgesIn(h.sink.take()); len(got) != 1 {
		t.Fatalf("PR_2 nudged in the evening: %v", got)
	}
	h.advance(24 * time.Hour) // 21:00 next day: PR_2 due, and still daytime
	h.cycle(Options{})
	h.sink.take()
	h.advance(2 * time.Hour) // 23:00
	h.gh.PRs = []github.PR{waiting("PR_2", 3)}
	h.advance(24 * time.Hour) // 23:00, PR_2's reminder is due at night
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 0 {
		t.Fatalf("night-time reminder must wait: %v", got)
	}
	h.advance(8*time.Hour + time.Minute) // 07:01
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 1 || len(h.sink.digests) != 0 {
		t.Fatalf("reminder at the end of quiet hours, never in a digest: %v %v", got, h.sink.digests)
	}
}

func TestNeedsMaintainerQuietHoursOffByRule(t *testing.T) {
	h := newHarness(t, nudgeCfg+`
[defaults.quiet_hours]
start = "22:00"
end = "07:00"
tz = "UTC"

[[rule]]
name = "nudges any time"
[rule.match]
events = ["needs_maintainer"]
[rule.then]
quiet_hours = {}
`)
	h.at(12, 0)
	h.cycle(Options{})
	h.at(23, 0)
	h.gh.PRs = []github.PR{waiting("PR_1", 2)}
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 1 {
		t.Fatalf("a rule that turns quiet hours off lets the nudge go at night: %v", got)
	}
}
