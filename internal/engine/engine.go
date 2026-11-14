// Package engine runs one poll cycle: fetch, classify, evaluate rules,
// dedupe, deliver, record.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/classify"
	"github.com/jflowers/gh-slack-notify/internal/config"
	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/github"
	"github.com/jflowers/gh-slack-notify/internal/rules"
	"github.com/jflowers/gh-slack-notify/internal/state"
)

// Overlap re-reads a little history each cycle so items GitHub indexes late
// aren't missed; dedupe drops the repeats.
const Overlap = 2 * time.Minute

// Retention is how long dedupe and thread rows are kept.
const Retention = 30 * 24 * time.Hour

// ThreadConcurrency bounds parallel thread fetches (GitHub discourages
// heavy concurrency; 6 keeps a backfill fast without tripping secondary limits).
const ThreadConcurrency = 6

// GitHub is the API surface the engine needs.
type GitHub interface {
	classify.API
	Notifications(ctx context.Context, since time.Time, ifModifiedSince string) (github.NotificationsResult, error)
	MyOpenPRs(ctx context.Context, login string, detail func(github.PR) bool) ([]github.PR, error)
}

// RouteError is a delivery that failed permanently on one route.
type RouteError struct {
	Route string
	Err   error
}

// Sink delivers a notification to one route and says where it landed.
type Sink interface {
	Deliver(ctx context.Context, e event.Event, route string) (channel, ts string, err error)
}

// DeliveryErrors lets the engine tell the sink's failure modes apart. main
// wires in the slack package's classifiers; a nil func treats every error
// as transient.
type DeliveryErrors struct {
	Permanent  func(error) bool          // retrying this route is pointless
	RetryAfter func(error) time.Duration // the server asked us to wait
}

// MaxDeliveryAge is how long an undeliverable event stays in the outbox.
const MaxDeliveryAge = 24 * time.Hour

// MaxBackoff caps the wait between delivery attempts.
const MaxBackoff = 10 * time.Minute

// Engine holds the long-lived pieces of the notifier.
type Engine struct {
	Config *config.Config
	GitHub GitHub
	DB     *state.DB
	Sink   Sink // nil only with Options.DryRun
	Errors DeliveryErrors
	Now    func() time.Time
	Log    *slog.Logger
}

// Options tune one cycle.
type Options struct {
	DryRun   bool          // compute everything, deliver nothing, write no state
	Backfill time.Duration // also consider activity this far back
}

// Outcome is one new event and what the rules decided.
type Outcome struct {
	Event    event.Event
	Decision rules.Decision
}

// Report summarizes one cycle.
type Report struct {
	Outcomes     []Outcome
	Threads      int  // notification threads examined
	NotModified  bool // notifications feed returned 304
	PRs          int  // open PRs checked for readiness
	Warnings     []string
	PollInterval time.Duration // GitHub's requested minimum, if any
	SourceFailed bool          // the notifications feed or the PR query failed
	Errors       []error       // GitHub errors behind the warnings, for alerting
	Dropped      []RouteError  // routes that failed for good this cycle

	Delivered int   // messages posted this cycle (including retries)
	Backlog   int   // events still waiting in the outbox
	SlackErr  error // why delivery stopped early, if it did
}

func (e *Engine) classifier() classify.Classifier {
	return classify.Classifier{User: e.Config.GitHub.User, IgnoreSelf: e.Config.IgnoreSelf()}
}

func (e *Engine) readyRules() classify.ReadyRules {
	return classify.ReadyRules{RequireApproval: e.Config.RequireApproval(), RequireChecks: e.Config.RequireChecks()}
}

func (e *Engine) log() *slog.Logger {
	if e.Log != nil {
		return e.Log
	}
	return slog.Default()
}

// Cycle runs one poll. State changes commit only when the cycle finishes and
// DryRun is false.
func (e *Engine) Cycle(ctx context.Context, opts Options) (rep Report, err error) {
	if e.Sink == nil && !opts.DryRun {
		return rep, fmt.Errorf("engine: no sink configured")
	}
	now := e.Now()
	tx, err := e.DB.Begin(ctx)
	if err != nil {
		return rep, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	initAt, err := tx.GetTime("initialized_at")
	if err != nil {
		return rep, err
	}
	firstRun := initAt.IsZero()
	notifSince, err := tx.GetTime("notifications_since")
	if err != nil {
		return rep, err
	}
	lastMod, err := tx.Get("notifications_last_modified")
	if err != nil {
		return rep, err
	}
	if firstRun {
		// No backfill by default: start watching from now.
		notifSince = now
		if err := tx.SetTime("initialized_at", now); err != nil {
			return rep, err
		}
	}
	floor := time.Time{}
	if opts.Backfill > 0 {
		floor = now.Add(-opts.Backfill)
		if floor.Before(notifSince) {
			notifSince = floor
		}
		lastMod = "" // a 304 would hide the backfill window
	}

	events := e.pollThreads(ctx, tx, &rep, notifSince, floor, lastMod, now)
	events = append(events, e.pollReady(ctx, tx, &rep, firstRun && opts.Backfill == 0, now)...)

	sort.SliceStable(events, func(i, j int) bool { return events[i].At.Before(events[j].At) })
	inCycle := map[string]bool{}
	for _, ev := range events {
		if inCycle[ev.ID] {
			continue
		}
		inCycle[ev.ID] = true
		seen, err := tx.Seen(ev.ID)
		if err != nil {
			return rep, err
		}
		if seen {
			continue
		}
		d := rules.Evaluate(e.Config, ev)
		// Notifying events go into the outbox in this transaction, together
		// with the watermarks that found them, and are sent after it commits.
		var payload []byte
		if d.Notify {
			if payload, err = json.Marshal(ev); err != nil {
				return rep, err
			}
		}
		if err := tx.Record(ev.ID, string(ev.Type), ev.Ref(), d.Notify, strings.Join(d.Route, ","), now, payload); err != nil {
			return rep, err
		}
		rep.Outcomes = append(rep.Outcomes, Outcome{Event: ev, Decision: d})
	}

	if err := tx.Prune(now, Retention); err != nil {
		return rep, err
	}
	if opts.DryRun {
		return rep, nil
	}
	if err := tx.Commit(); err != nil {
		return rep, err
	}
	committed = true
	return rep, e.Flush(ctx, &rep)
}

// Flush sends what is due in the outbox. Each delivery is recorded as soon
// as Slack accepts it, so a crash can repeat at most one message and an
// outage loses nothing: failed events wait with backoff, for up to
// MaxDeliveryAge. Transient trouble stops the flush (Slack is likely down,
// and stopping keeps messages in order); a permanent error only drops the
// route it happened on.
func (e *Engine) Flush(ctx context.Context, rep *Report) error {
	now := e.Now()
	due, err := e.DB.Pending(ctx, now)
	if err != nil {
		return err
	}
	is := func(f func(error) bool, err error) bool { return f != nil && f(err) }
	for _, q := range due {
		var ev event.Event
		if err := json.Unmarshal(q.Payload, &ev); err != nil {
			rep.Warnings = append(rep.Warnings, q.ID+": bad outbox payload: "+err.Error())
			if err := e.DB.Done(ctx, q.ID, "bad payload"); err != nil {
				return err
			}
			continue
		}
		var lastPerm string
		for _, route := range q.Routes {
			ch, ts, err := e.Sink.Deliver(ctx, ev, route)
			switch {
			case err == nil:
				rep.Delivered++
				e.log().Info("sent", "event", ev.ID, "type", ev.Type, "ref", ev.Ref(), "route", route)
				if err := e.DB.Delivered(ctx, q.ID, route, ch, ts, "", now); err != nil {
					return err
				}
				continue
			case is(e.Errors.Permanent, err):
				lastPerm = err.Error()
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s → %s: %v (dropped)", ev.ID, route, err))
				rep.Dropped = append(rep.Dropped, RouteError{Route: route, Err: err})
				if err := e.DB.Delivered(ctx, q.ID, route, "", "", err.Error(), now); err != nil {
					return err
				}
				continue
			}
			// Transient (including a bad token, which a human can fix):
			// keep the event and try again later.
			rep.SlackErr = err
			if now.Sub(q.At) > MaxDeliveryAge {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s: gave up after %s: %v", ev.ID, MaxDeliveryAge, err))
				return e.finish(ctx, rep, q.ID, "gave up: "+err.Error())
			}
			wait := backoff(q.Attempts)
			if ra := retryAfter(e.Errors.RetryAfter, err); ra > wait {
				wait = ra
			}
			if err := e.DB.Retry(ctx, q.ID, err.Error(), now.Add(wait)); err != nil {
				return err
			}
			return e.finish(ctx, rep, "", "")
		}
		if err := e.DB.Done(ctx, q.ID, lastPerm); err != nil {
			return err
		}
	}
	return e.finish(ctx, rep, "", "")
}

func (e *Engine) finish(ctx context.Context, rep *Report, doneID, why string) error {
	if doneID != "" {
		if err := e.DB.Done(ctx, doneID, why); err != nil {
			return err
		}
	}
	n, err := e.DB.Backlog(ctx)
	rep.Backlog = n
	return err
}

func retryAfter(f func(error) time.Duration, err error) time.Duration {
	if f == nil {
		return 0
	}
	return f(err)
}

// backoff is 30s, 1m, 2m, … capped at MaxBackoff.
func backoff(attempts int) time.Duration {
	d := 30 * time.Second
	for i := 0; i < attempts && d < MaxBackoff; i++ {
		d *= 2
	}
	return min(d, MaxBackoff)
}

// pollThreads reads the notifications feed and classifies each changed
// thread. Watermarks only advance for threads that were read successfully;
// the feed watermark only advances when every thread was.
func (e *Engine) pollThreads(ctx context.Context, tx *state.Tx, rep *Report, notifSince, floor time.Time, lastMod string, now time.Time) []event.Event {
	res, err := e.GitHub.Notifications(ctx, notifSince.Add(-Overlap), lastMod)
	if err != nil {
		rep.Warnings = append(rep.Warnings, "notifications: "+err.Error())
		rep.Errors = append(rep.Errors, err)
		rep.SourceFailed = true
		return nil
	}
	rep.PollInterval = res.PollInterval
	allOK := true
	var out []event.Event
	if res.NotModified {
		rep.NotModified = true
	} else {
		type job struct {
			key, repo string
			num       int
			since     time.Time
			evs       []event.Event
			err       error
		}
		var jobs []*job
		done := map[string]bool{}
		for _, n := range res.Threads {
			if n.Subject.Type != "Issue" && n.Subject.Type != "PullRequest" {
				continue
			}
			repo, num := n.Repository.FullName, n.Number()
			key := repo + "#" + strconv.Itoa(num)
			if num == 0 || done[key] {
				continue
			}
			done[key] = true
			since, err := tx.ThreadSince(key)
			if err != nil {
				rep.Warnings = append(rep.Warnings, key+": "+err.Error())
				allOK = false
				continue
			}
			if since.IsZero() || since.After(notifSince) {
				since = notifSince
			}
			if !floor.IsZero() && floor.Before(since) {
				since = floor
			}
			jobs = append(jobs, &job{key: key, repo: repo, num: num, since: since})
		}
		rep.Threads = len(jobs)

		// Fetch threads in parallel; state is only touched afterwards, on
		// this goroutine, because the transaction isn't concurrency-safe.
		sem := make(chan struct{}, ThreadConcurrency)
		var wg sync.WaitGroup
		cls := e.classifier()
		for _, j := range jobs {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() { <-sem; wg.Done() }()
				j.evs, j.err = cls.Thread(ctx, e.GitHub, j.repo, j.num, j.since.Add(-Overlap))
			}()
		}
		wg.Wait()

		for _, j := range jobs {
			if j.err != nil {
				if !github.IsNotFound(j.err) {
					allOK = false // retry next cycle; a deleted thread is just skipped
				}
				rep.Warnings = append(rep.Warnings, j.key+": "+j.err.Error())
				rep.Errors = append(rep.Errors, j.err)
				continue
			}
			out = append(out, j.evs...)
			if err := tx.SetThreadSince(j.key, now); err != nil {
				rep.Warnings = append(rep.Warnings, j.key+": "+err.Error())
				allOK = false
			}
		}
	}
	if allOK {
		if err := tx.SetTime("notifications_since", now); err != nil {
			rep.Warnings = append(rep.Warnings, err.Error())
		}
		if res.LastModified != "" {
			if err := tx.Set("notifications_last_modified", res.LastModified); err != nil {
				rep.Warnings = append(rep.Warnings, err.Error())
			}
		}
	}
	return out
}

// pollReady checks the user's open PRs and emits ready_to_merge on the
// transition into ready. quietFirstSight suppresses PRs that are already
// ready the first time the notifier ever runs.
func (e *Engine) pollReady(ctx context.Context, tx *state.Tx, rep *Report, quietFirstSight bool, now time.Time) []event.Event {
	rr := e.readyRules()
	prs, err := e.GitHub.MyOpenPRs(ctx, e.Config.GitHub.User, func(p github.PR) bool { return classify.NeedsDetail(p, rr) })
	if err != nil {
		rep.Warnings = append(rep.Warnings, "open PRs: "+err.Error())
		rep.Errors = append(rep.Errors, err)
		rep.SourceFailed = true
		return nil
	}
	rep.PRs = len(prs)
	var out []event.Event
	for _, pr := range prs {
		ref := pr.Repo + "#" + strconv.Itoa(pr.Number)
		prev, err := tx.PRReadiness(pr.ID)
		if err != nil {
			rep.Warnings = append(rep.Warnings, ref+": "+err.Error())
			continue
		}
		r, why := classify.Assess(pr, rr)
		if r == classify.Unknown {
			if prev.Known { // keep it from being pruned; no state change
				_ = tx.SetPRReadiness(pr.ID, ref, prev.Ready, prev.HeadSHA, now)
			}
			e.log().Debug("readiness unknown", "pr", ref, "why", why)
			continue
		}
		ready := r == classify.Ready
		fire := ready && ((prev.Known && !prev.Ready) || (!prev.Known && !quietFirstSight))
		if fire {
			out = append(out, classify.ReadyEvent(pr, e.Config.GitHub.User, now))
		}
		if err := tx.SetPRReadiness(pr.ID, ref, ready, pr.HeadSHA, now); err != nil {
			rep.Warnings = append(rep.Warnings, ref+": "+err.Error())
		}
	}
	if err := tx.PrunePRs(now); err != nil {
		rep.Warnings = append(rep.Warnings, err.Error())
	}
	return out
}
