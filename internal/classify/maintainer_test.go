package classify

import (
	"testing"

	"github.com/jflowers/gh-slack-notify/internal/github"
)

func TestAwaitingMaintainer(t *testing.T) {
	base := github.PR{Detailed: true, Mergeable: "MERGEABLE", ChecksState: "SUCCESS"}
	rr := ReadyRules{RequireApproval: true, RequireChecks: true}
	cases := []struct {
		name string
		mod  func(*github.PR)
		want Readiness
	}{
		{"required review blocks it", func(p *github.PR) { p.ReviewDecision, p.MergeStateStatus = "REVIEW_REQUIRED", "BLOCKED" }, Ready},
		{"no protection, no approval yet", func(p *github.PR) { p.MergeStateStatus = "CLEAN" }, Ready},
		{"no checks at all", func(p *github.PR) { p.MergeStateStatus, p.ChecksState = "CLEAN", "" }, Ready},
		{"draft", func(p *github.PR) { p.Draft, p.MergeStateStatus = true, "CLEAN" }, NotReady},
		{"already approved", func(p *github.PR) { p.ReviewDecision, p.MergeStateStatus = "APPROVED", "CLEAN" }, NotReady},
		{"approved without protection", func(p *github.PR) { p.Approvals, p.MergeStateStatus = 1, "CLEAN" }, NotReady},
		{"changes requested", func(p *github.PR) { p.ChangesReqs, p.MergeStateStatus = 1, "CLEAN" }, NotReady},
		{"conflicts", func(p *github.PR) { p.Mergeable, p.MergeStateStatus = "CONFLICTING", "DIRTY" }, NotReady},
		{"checks failing", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.ChecksState = "REVIEW_REQUIRED", "BLOCKED", "FAILURE"
		}, NotReady},
		{"an open review thread", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.UnresolvedThreads = "REVIEW_REQUIRED", "BLOCKED", 1
		}, NotReady},
		{"checks running", func(p *github.PR) { p.MergeStateStatus, p.ChecksState = "CLEAN", "PENDING" }, NotReady},
		{"behind base", func(p *github.PR) { p.ReviewDecision, p.MergeStateStatus = "REVIEW_REQUIRED", "BEHIND" }, NotReady},
		{"still computing", func(p *github.PR) { p.Mergeable = "UNKNOWN" }, Unknown},
		{"no details", func(p *github.PR) { p.Detailed, p.MergeStateStatus = false, "CLEAN" }, Unknown},
	}
	for _, c := range cases {
		p := base
		c.mod(&p)
		if got, why := AwaitingMaintainer(p, rr); got != c.want {
			t.Errorf("%s: got %v (%s), want %v", c.name, got, why, c.want)
		}
	}
	// Without the approval requirement an unprotected clean PR is simply
	// ready to merge, not waiting on anyone.
	p := base
	p.MergeStateStatus = "CLEAN"
	if got, _ := AwaitingMaintainer(p, ReadyRules{}); got != NotReady {
		t.Errorf("require_approval=false: got %v", got)
	}
}
