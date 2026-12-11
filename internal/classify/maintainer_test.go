package classify

import (
	"testing"

	"github.com/jflowers/gh-slack-notify/internal/github"
)

func TestAwaitingMaintainer(t *testing.T) {
	base := github.PR{Detailed: true, Mergeable: "MERGEABLE", RequiredChecksState: "SUCCESS"}
	rr := ReadyRules{RequireApproval: true, RequireChecks: true}
	cases := []struct {
		name string
		mod  func(*github.PR)
		want Readiness
	}{
		{"required review blocks it", func(p *github.PR) { p.ReviewDecision, p.MergeStateStatus = "REVIEW_REQUIRED", "BLOCKED" }, Ready},
		{"no protection, no approval yet", func(p *github.PR) { p.MergeStateStatus = "CLEAN" }, Ready},
		{"no checks at all", func(p *github.PR) { p.MergeStateStatus, p.RequiredChecksState = "CLEAN", "" }, Ready},
		{"draft", func(p *github.PR) { p.Draft, p.MergeStateStatus = true, "CLEAN" }, NotReady},
		{"already approved", func(p *github.PR) { p.ReviewDecision, p.MergeStateStatus = "APPROVED", "CLEAN" }, NotReady},
		{"approved without protection", func(p *github.PR) { p.Approvals, p.MergeStateStatus = 1, "CLEAN" }, NotReady},
		{"changes requested", func(p *github.PR) { p.ChangesReqs, p.MergeStateStatus = 1, "CLEAN" }, NotReady},
		{"changes requested, per GitHub", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.ChangesReqs = "CHANGES_REQUESTED", "BLOCKED", 1
		}, NotReady},
		{"a change request GitHub ignores", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.ChangesReqs = "REVIEW_REQUIRED", "BLOCKED", 1
		}, Ready},
		{"conflicts", func(p *github.PR) { p.Mergeable, p.MergeStateStatus = "CONFLICTING", "DIRTY" }, NotReady},
		{"checks failing", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.RequiredChecksState = "REVIEW_REQUIRED", "BLOCKED", "FAILURE"
		}, NotReady},
		{"an open review thread", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.UnresolvedThreads = "REVIEW_REQUIRED", "BLOCKED", 1
		}, NotReady},
		{"only an optional check failing", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.ChecksState = "REVIEW_REQUIRED", "BLOCKED", "FAILURE"
		}, Ready},
		{"a required status not reported yet", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.RequiredChecksState = "REVIEW_REQUIRED", "BLOCKED", "EXPECTED"
		}, NotReady},
		{"checks running", func(p *github.PR) { p.MergeStateStatus, p.RequiredChecksState = "CLEAN", "PENDING" }, NotReady},
		// fullsend-ai/fullsend#10257: required checks done 90 s after opening,
		// most of CI (optional) still running, one optional check already failed.
		// Without the required names, a running check may be a required one
		// in disguise, so it holds the nudge.
		{"required checks done, optional ones still running, required names unknown", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.ChecksState, p.ChecksRunning = "REVIEW_REQUIRED", "BLOCKED", "FAILURE", 18
		}, NotReady},
		// fullsend-ai/agents#2398: every required check present and green, one
		// optional check (dispatch / Route) left in_progress by a run that ended.
		{"required checks done and all there, an optional one still running", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.ChecksRunning, p.RequiredKnown = "REVIEW_REQUIRED", "BLOCKED", 1, true
		}, Ready},
		{"required check running, required names known", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.RequiredChecksState, p.ChecksRunning, p.RequiredKnown = "REVIEW_REQUIRED", "BLOCKED", "PENDING", 1, true
		}, NotReady},
		{"a required check not started yet", func(p *github.PR) {
			p.ReviewDecision, p.MergeStateStatus, p.MissingRequired = "REVIEW_REQUIRED", "BLOCKED", []string{"behaviour-github-emulator"}
		}, NotReady},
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
