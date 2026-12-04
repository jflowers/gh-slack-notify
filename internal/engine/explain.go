package engine

import (
	"context"
	"strings"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/classify"
	"github.com/jflowers/gh-slack-notify/internal/github"
	"github.com/jflowers/gh-slack-notify/internal/rules"
)

// ReadyInfo explains a PR's current merge readiness.
type ReadyInfo struct {
	State    string // "ready", "not ready", "unknown"
	Why      string
	Outcome  Outcome // what a ready_to_merge event would do under the rules
	Assessed bool
}

// Explanation is every event a thread's full history would produce today,
// with rule decisions. It reads no state and writes none.
type Explanation struct {
	Outcomes []Outcome
	Ready    *ReadyInfo // only for open PRs authored by the user
	Awaiting *ReadyInfo // needs_maintainer, likewise
}

// Explain classifies the whole history of repo#n and evaluates the rules.
func (e *Engine) Explain(ctx context.Context, repo string, n int) (Explanation, error) {
	var ex Explanation
	evs, err := e.classifier().Thread(ctx, e.GitHub, repo, n, time.Time{})
	if err != nil {
		return ex, err
	}
	for _, ev := range evs {
		ex.Outcomes = append(ex.Outcomes, Outcome{Event: ev, Decision: rules.Evaluate(e.Config, ev)})
	}

	iss, err := e.GitHub.Issue(ctx, repo, n)
	if err != nil || !iss.IsPR() || iss.State != "open" || !strings.EqualFold(iss.User.Login, e.Config.GitHub.User) {
		return ex, nil
	}
	prs, err := e.GitHub.MyOpenPRs(ctx, e.Config.GitHub.User, func(p github.PR) bool {
		return strings.EqualFold(p.Repo, repo) && p.Number == n
	})
	if err != nil {
		return ex, err
	}
	for _, pr := range prs {
		if !strings.EqualFold(pr.Repo, repo) || pr.Number != n {
			continue
		}
		r, why := classify.Assess(pr, e.readyRules())
		info := &ReadyInfo{Why: why, Assessed: true}
		switch r {
		case classify.Ready:
			info.State = "ready"
		case classify.NotReady:
			info.State = "not ready"
		default:
			info.State = "unknown"
		}
		ev := classify.ReadyEvent(pr, e.Config.GitHub.User, e.Now())
		info.Outcome = Outcome{Event: ev, Decision: rules.Evaluate(e.Config, ev)}
		ex.Ready = info

		r, why = classify.AwaitingMaintainer(pr, e.readyRules())
		aw := &ReadyInfo{Why: why, Assessed: true, State: map[classify.Readiness]string{
			classify.Ready: "waiting only on a maintainer", classify.NotReady: "no", classify.Unknown: "unknown"}[r]}
		nev := classify.NeedsMaintainerEvent(pr, e.Config.GitHub.User, e.Config.Maintainer.Ping(), e.Config.Maintainer.AuthorPing(), e.Now())
		aw.Outcome = Outcome{Event: nev, Decision: rules.Evaluate(e.Config, nev)}
		ex.Awaiting = aw
	}
	return ex, nil
}
