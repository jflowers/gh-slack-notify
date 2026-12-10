package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/classify"
	"github.com/jflowers/gh-slack-notify/internal/config"
	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/github"
	"github.com/jflowers/gh-slack-notify/internal/rules"
	"github.com/jflowers/gh-slack-notify/internal/state"
)

// Nudges asked for by hand (gh-slack-notify nudge, which gh-hud runs over
// ssh). The command can't send them itself: on the server the tokens and
// webhook URLs are the service's credentials alone. So it leaves a request
// in the state database, and the daemon, which looks for requests every
// RunHooks.Requests while it waits between polls, sends the nudge.
//
// A nudge by hand goes wherever the rules route needs_maintainer for the
// PR's repo, at once: you asked, so neither the PR's state (anything but
// open and ready for review) nor quiet hours hold it, and it resets the
// automatic reminder's clock as an automatic nudge would.

// NudgeRequestTTL is how long a request waits for the daemon. One older
// than that fails rather than pinging the maintainers long after you asked
// (the daemon was down).
const NudgeRequestTTL = 10 * time.Minute

// PRReader reads one PR by number; the GitHub client is one.
type PRReader interface {
	PullRequest(ctx context.Context, repo string, n int) (github.OnePR, error)
}

// NudgeRoutes says where a nudge about repo's PRs would go: the routes,
// or why none.
func NudgeRoutes(cfg *config.Config, repo string) (routes []string, why string) {
	ev := event.Event{Type: event.NeedsMaintainer, Kind: event.PR, Repo: repo}
	d := rules.Evaluate(cfg, ev)
	switch {
	case !d.Notify:
		return nil, fmt.Sprintf("no rule turns needs_maintainer on for %s (%s)", repo, d.Reason)
	case len(d.Route) == 0:
		return nil, fmt.Sprintf("no rule routes needs_maintainer for %s", repo)
	}
	return d.Route, ""
}

// HandleNudgeRequests sends the nudges asked for by hand: each goes into
// the outbox with its request, and then the outbox is flushed. A request
// that can't be sent is closed as failed, saying why.
func (e *Engine) HandleNudgeRequests(ctx context.Context) error {
	reqs, err := e.DB.OpenNudgeRequests(ctx)
	if err != nil || len(reqs) == 0 {
		return err
	}
	queued := 0
	for _, r := range reqs {
		ok, err := e.nudgeByHand(ctx, r)
		if err != nil {
			return err
		}
		if ok {
			queued++
		}
	}
	if queued == 0 {
		return nil
	}
	var rep Report
	err = e.Flush(ctx, &rep)
	for _, w := range rep.Warnings {
		e.log().Warn(w)
	}
	if rep.SlackErr != nil {
		e.log().Error("slack delivery failing; the nudge is queued", "err", rep.SlackErr)
	}
	return err
}

// nudgeByHand queues one request's nudge (ok) or closes it as failed.
func (e *Engine) nudgeByHand(ctx context.Context, r state.NudgeRequest) (ok bool, err error) {
	now := e.Now()
	fail := func(why string) (bool, error) {
		e.log().Warn("not nudging by hand", "ref", r.Ref, "why", why)
		return false, e.DB.FailNudgeRequest(ctx, r.ID, why, now)
	}
	if now.Sub(r.RequestedAt) > NudgeRequestTTL {
		return fail(fmt.Sprintf("the notifier didn't get to it within %s", NudgeRequestTTL))
	}
	repo, n, perr := SplitRef(r.Ref)
	if perr != nil {
		return fail(perr.Error())
	}
	gh, can := e.GitHub.(PRReader)
	if !can {
		return fail("this notifier can't read single PRs")
	}
	pr, err := gh.PullRequest(ctx, repo, n)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err() // shutting down: the request stays open
		}
		if github.IsNotFound(err) {
			return fail(r.Ref + " isn't a pull request")
		}
		return fail("can't read " + r.Ref + ": " + err.Error())
	}
	switch {
	case pr.State == "MERGED":
		return fail(r.Ref + " is already merged")
	case pr.State != "OPEN":
		return fail(r.Ref + " is closed")
	case pr.Draft:
		return fail(r.Ref + " is a draft")
	}
	m := e.Config.Maintainer
	ev := classify.NeedsMaintainerEvent(pr.PR, pr.Author, m.Ping(), m.AuthorPing(), now)
	ev.ID += ":hand"
	d := rules.Evaluate(e.Config, ev)
	if !d.Notify || len(d.Route) == 0 {
		_, why := NudgeRoutes(e.Config, pr.Repo)
		return fail(why)
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return false, err
	}
	tx, err := e.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	ref := ev.Ref()
	if err = tx.Record(state.Rec{ID: ev.ID, Type: string(ev.Type), Ref: ref, Notified: true,
		Route: strings.Join(d.Route, ","), At: now, Payload: payload}); err != nil {
		return false, err
	}
	if err = tx.SetNudge(pr.ID, ref, now, now); err != nil {
		return false, err
	}
	if err = tx.QueueNudgeRequest(r.ID, ev.ID, now); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	e.log().Info("nudging by hand", "ref", ref, "route", d.Route)
	return true, nil
}

// SplitRef splits "owner/name#N".
func SplitRef(ref string) (repo string, n int, err error) {
	repo, num, ok := strings.Cut(ref, "#")
	if ok {
		n, err = strconv.Atoi(num)
	}
	if !ok || err != nil || n <= 0 || strings.Count(repo, "/") != 1 {
		return "", 0, fmt.Errorf("%q is not owner/name#N", ref)
	}
	return repo, n, nil
}
