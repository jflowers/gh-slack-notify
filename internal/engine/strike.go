package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/github"
	"github.com/jflowers/gh-slack-notify/internal/state"
)

// Striker is a Sink that can edit a nudge it posted, to strike it through
// once the PR is settled. A sink without it leaves nudges as they are.
type Striker interface {
	Strike(ctx context.Context, e event.Event, outcome, route, channel, ts string) error
}

// settleNudges finds PRs nudged about that are no longer among open (my
// open PRs, just fetched), reads each one's state, and marks its nudges
// for striking through when it was merged or closed. A PR the search
// missed but that is still open is left alone. Only nudges a bot token
// posted are considered: webhook posts can't be edited.
func (e *Engine) settleNudges(ctx context.Context, tx *state.Tx, rep *Report, open []github.PR) {
	if _, ok := e.Sink.(Striker); !ok && e.Sink != nil {
		return
	}
	refs, err := tx.UnstruckNudgeRefs()
	if err != nil {
		rep.Warnings = append(rep.Warnings, "struck nudges: "+err.Error())
		return
	}
	isOpen := map[string]bool{}
	for _, p := range open {
		isOpen[strings.ToLower(p.Repo+"#"+strconv.Itoa(p.Number))] = true
	}
	for _, ref := range refs {
		if isOpen[strings.ToLower(ref)] {
			continue
		}
		repo, num, ok := strings.Cut(ref, "#")
		n, err := strconv.Atoi(num)
		if !ok || err != nil {
			continue
		}
		outcome := ""
		pr, err := e.GitHub.PullRequest(ctx, repo, n)
		var api *github.APIError
		switch {
		case errors.As(err, &api) && api.Status == 404:
			outcome = state.StrikeGone
		case err != nil:
			rep.Warnings = append(rep.Warnings, ref+": nudge outcome: "+err.Error())
			continue
		case pr.State == "MERGED":
			outcome = state.StrikeMerged
		case pr.State == "CLOSED":
			outcome = state.StrikeClosed
		default:
			continue // still open: the search just didn't list it
		}
		if err := tx.MarkStrike(ref, outcome); err != nil {
			rep.Warnings = append(rep.Warnings, ref+": "+err.Error())
		}
	}
}

// strike edits the nudges settleNudges marked. A transient error stops
// until the next flush; one that won't fix itself (the message was
// deleted, say) gives that message up.
func (e *Engine) strike(ctx context.Context, rep *Report) error {
	st, ok := e.Sink.(Striker)
	if !ok {
		return nil
	}
	due, err := e.DB.PendingStrikes(ctx)
	if err != nil {
		return err
	}
	for _, s := range due {
		now := e.Now()
		var ev event.Event
		failure := ""
		switch {
		case s.Outcome == state.StrikeGone:
			failure = "PR not found"
		case json.Unmarshal(s.Payload, &ev) != nil:
			failure = "bad payload"
		default:
			err := st.Strike(ctx, ev, s.Outcome, s.Route, s.Channel, s.TS)
			if err != nil && !(e.Errors.Permanent != nil && e.Errors.Permanent(err)) {
				rep.SlackErr = err
				return nil
			}
			if err != nil {
				failure = err.Error()
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s → %s: can't strike through: %v", s.EventID, s.Route, err))
			} else {
				e.log().Info("struck through nudge", "event", s.EventID, "ref", ev.Ref(), "route", s.Route, "outcome", s.Outcome)
			}
		}
		if err := e.DB.Struck(ctx, s.EventID, s.Route, failure, now); err != nil {
			return err
		}
	}
	return nil
}
