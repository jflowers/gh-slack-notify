package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/github"
)

// fullsend-ai/fullsend#10257: three required checks done, the fourth (a
// matrix's summary job) not created yet.
func TestNudgeWaitsForRequiredCheckToAppear(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	h.gh.Required = map[string][]string{"fullsend-ai/fullsend@main": {"behaviour", "behaviour-github-emulator", "playback", "semgrep"}}
	h.cycle(Options{}) // first run
	p := waiting("PR_1", 2)
	p.BaseRef, p.CheckNames = "main", []string{"behaviour", "playback", "semgrep", "behaviour-github-emulator (f)"}
	h.gh.PRs = []github.PR{p}
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 0 {
		t.Fatalf("a required check hasn't appeared: no nudge, got %v", got)
	}
	h.advance(time.Minute)
	h.cycle(Options{})
	if h.gh.RequiredN != 1 {
		t.Fatalf("required checks read %d times, want 1 (cached)", h.gh.RequiredN)
	}
	p.CheckNames = append(p.CheckNames, "behaviour-github-emulator")
	h.gh.PRs = []github.PR{p}
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 1 {
		t.Fatalf("all required checks there and green: want a nudge, got %v", got)
	}
}

func TestNudgeWhenRequiredChecksUnreadable(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	h.gh.RequiredErr = errors.New("403")
	h.cycle(Options{})
	p := waiting("PR_1", 2)
	p.BaseRef, p.CheckNames = "main", []string{"semgrep"}
	h.gh.PRs = []github.PR{p}
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 1 {
		t.Fatalf("unreadable rules: judge by the checks present, got %v", got)
	}
}

// Without the required names, a running check might be a required one, so
// the nudge waits for every check to finish.
func TestNudgeWaitsForAllChecksWhenRequiredUnreadable(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	h.gh.RequiredErr = errors.New("403")
	h.cycle(Options{})
	p := waiting("PR_1", 2)
	p.BaseRef, p.CheckNames, p.ChecksRunning = "main", []string{"semgrep", "e2e"}, 1
	h.gh.PRs = []github.PR{p}
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 0 {
		t.Fatalf("required checks unknown and a check running: no nudge, got %v", got)
	}
	p.ChecksRunning = 0
	h.gh.PRs = []github.PR{p}
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 1 {
		t.Fatalf("every check finished: want a nudge, got %v", got)
	}
}

// fullsend-ai/agents#2398: every required check there and green, and an
// optional one (dispatch / Route) stuck in_progress after its run ended.
func TestNudgeIgnoresRunningOptionalCheck(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	h.gh.Required = map[string][]string{"fullsend-ai/agents@main": {"test", "commit-lint"}}
	h.cycle(Options{})
	p := waiting("PR_1", 2398)
	p.Repo, p.BaseRef, p.ChecksRunning = "fullsend-ai/agents", "main", 1
	p.CheckNames = []string{"test", "commit-lint", "dispatch / Route"}
	h.gh.PRs = []github.PR{p}
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 1 {
		t.Fatalf("only an optional check running: want a nudge, got %v", got)
	}
}

// jflowers/dotfiles: no rule routes its nudges, so its required checks
// (which its plan doesn't even offer) are never looked up.
func TestNoRequiredLookupForUnroutedNudge(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	h.cycle(Options{})
	p := waiting("PR_1", 2)
	p.Repo, p.BaseRef, p.CheckNames = "jflowers/dotfiles", "main", []string{"lint"}
	h.gh.PRs = []github.PR{p}
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudgesIn(h.sink.take()); len(got) != 0 {
		t.Fatalf("unrouted nudge sent: %v", got)
	}
	if h.gh.RequiredN != 0 {
		t.Fatalf("required checks read %d times for an unrouted nudge, want 0", h.gh.RequiredN)
	}
}
