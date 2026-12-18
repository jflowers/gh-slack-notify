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

// MergedOverlap is how far back each merged-PR search reaches before the
// previous one. GitHub's search index can lag a merge by minutes; seen-event
// dedupe makes the overlap free.
const MergedOverlap = time.Hour

// ThreadConcurrency bounds parallel thread fetches (GitHub discourages
// heavy concurrency; 6 keeps a backfill fast without tripping secondary limits).
const ThreadConcurrency = 6

// GitHub is the API surface the engine needs.
type GitHub interface {
	classify.API
	Notifications(ctx context.Context, since time.Time, ifModifiedSince string) (github.NotificationsResult, error)
	MyOpenPRs(ctx context.Context, login string, detail func(github.PR) bool) ([]github.PR, error)
	ReviewRequests(ctx context.Context, login string, teams bool) ([]github.ReviewRequest, error)
	MergedPRs(ctx context.Context, login string, since time.Time) ([]github.MergedPR, error)
	RequiredChecks(ctx context.Context, repo, branch string) ([]string, error)
	PullRequest(ctx context.Context, repo string, n int) (github.OnePR, error)
}

// RequiredTTL is how long a repo branch's required check names are cached.
const RequiredTTL = time.Hour

// RouteError is a delivery that failed permanently on one route.
type RouteError struct {
	Route string
	Err   error
}

// Thread is a message to reply under; zero means post a new message.
type Thread struct{ Channel, TS string }

// Sink delivers notifications and says where each landed.
type Sink interface {
	// Deliver posts one event to route, as a reply under thread if set.
	Deliver(ctx context.Context, e event.Event, route string, thread Thread) (channel, ts string, err error)
	// DeliverDigest posts one summary of events held by quiet hours.
	DeliverDigest(ctx context.Context, route string, evs []event.Event) (channel, ts string, err error)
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
	Config   *config.Config
	GitHub   GitHub
	DB       *state.DB
	Sink     Sink // nil only with Options.DryRun
	Errors   DeliveryErrors
	Now      func() time.Time
	Log      *slog.Logger
	reqMu    sync.Mutex
	required map[string]requiredChecks // "owner/name@branch"

	// Summarizer writes the PR summary in a nudge, when
	// [needs_maintainer] summary is on; nil leaves summaries out.
	Summarizer Summarizer
}

// Summarizer writes a short summary of a PR. model is the AI model to use,
// "" for the default.
type Summarizer interface {
	Summarize(ctx context.Context, repo string, n int, model string) (string, error)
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

	Delivered int   // messages posted this cycle (including retries and digests)
	Backlog   int   // events still waiting in the outbox (including held ones)
	Held      int   // of those, held by quiet hours for a digest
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
	events = append(events, e.pollReviewRequests(ctx, tx, &rep, floor, now)...)
	events = append(events, e.pollMerged(ctx, tx, &rep, floor, now)...)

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
		rec := state.Rec{ID: ev.ID, Type: string(ev.Type), Ref: ev.Ref(), Route: strings.Join(d.Route, ","), At: now}
		if d.Notify {
			if quiet, end := d.Quiet.Window(now); quiet {
				if d.Quiet.Mode == config.QuietDrop {
					d.Notify, d.Reason = false, "quiet hours ("+d.Quiet.String()+")"
				} else {
					d.HeldUntil, rec.HoldUntil, rec.Digest = end, end, true
				}
			}
		}
		// Notifying events go into the outbox in this transaction, together
		// with the watermarks that found them, and are sent after it commits.
		if d.Notify {
			rec.Notified = true
			if rec.Payload, err = json.Marshal(ev); err != nil {
				return rep, err
			}
		}
		if err := tx.Record(rec); err != nil {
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
// route it happened on. Events held by quiet hours go out first, as one
// digest per route.
func (e *Engine) Flush(ctx context.Context, rep *Report) error {
	now := e.Now()
	due, err := e.DB.Pending(ctx, now)
	if err != nil {
		return err
	}
	type item struct {
		q    state.Queued
		ev   event.Event
		left int    // routes not yet settled
		perm string // last permanent error, recorded when it's done
	}
	var items []*item
	digests := map[string][]*item{}
	var digestRoutes []string
	for _, q := range due {
		var ev event.Event
		if err := json.Unmarshal(q.Payload, &ev); err != nil {
			rep.Warnings = append(rep.Warnings, q.ID+": bad outbox payload: "+err.Error())
			if err := e.DB.Done(ctx, q.ID, "bad payload"); err != nil {
				return err
			}
			continue
		}
		if len(q.Routes) == 0 { // every route was settled before a crash
			if err := e.DB.Done(ctx, q.ID, ""); err != nil {
				return err
			}
			continue
		}
		it := &item{q: q, ev: ev, left: len(q.Routes)}
		items = append(items, it)
		if q.Digest {
			for _, r := range q.Routes {
				if digests[r] == nil {
					digestRoutes = append(digestRoutes, r)
				}
				digests[r] = append(digests[r], it)
			}
		}
	}

	// settle records one send to route covering its. stop means a
	// transient error: leave everything else for a later flush.
	settle := func(its []*item, route, ch, ts string, sendErr error) (stop bool, err error) {
		perm := sendErr != nil && e.Errors.Permanent != nil && e.Errors.Permanent(sendErr)
		if sendErr != nil && !perm {
			rep.SlackErr = sendErr
			for _, it := range its {
				if now.Sub(it.q.At) > MaxDeliveryAge {
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s: gave up after %s: %v", it.ev.ID, MaxDeliveryAge, sendErr))
					err = e.DB.Done(ctx, it.q.ID, "gave up: "+sendErr.Error())
				} else {
					wait := max(backoff(it.q.Attempts), retryAfter(e.Errors.RetryAfter, sendErr))
					err = e.DB.Retry(ctx, it.q.ID, sendErr.Error(), now.Add(wait))
				}
				if err != nil {
					return true, err
				}
			}
			return true, nil
		}
		failure := ""
		if perm {
			failure = sendErr.Error()
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s → %s: %v (dropped)", its[0].ev.ID, route, sendErr))
			rep.Dropped = append(rep.Dropped, RouteError{Route: route, Err: sendErr})
		} else {
			rep.Delivered++
		}
		for _, it := range its {
			if err := e.DB.Delivered(ctx, it.q.ID, route, ch, ts, failure, now); err != nil {
				return true, err
			}
			if perm {
				it.perm = failure
			}
			if it.left--; it.left == 0 {
				if err := e.DB.Done(ctx, it.q.ID, it.perm); err != nil {
					return true, err
				}
			}
		}
		return false, nil
	}

	for _, route := range digestRoutes {
		its := digests[route]
		evs := make([]event.Event, len(its))
		for i, it := range its {
			evs[i] = it.ev
		}
		ch, ts, sendErr := e.Sink.DeliverDigest(ctx, route, evs)
		if sendErr == nil {
			e.log().Info("sent digest", "route", route, "events", len(evs))
		}
		if stop, err := settle(its, route, ch, ts, sendErr); stop || err != nil {
			return e.finish(ctx, rep, err)
		}
	}

	for _, it := range items {
		if it.q.Digest {
			continue
		}
		if err := e.summarize(ctx, rep, it.q.ID, &it.ev); err != nil {
			return e.finish(ctx, rep, err)
		}
		for _, route := range it.q.Routes {
			var th Thread
			if e.Config.Slack.ThreadByItem {
				if th.Channel, th.TS, err = e.DB.ThreadRoot(ctx, it.ev.Ref(), route); err != nil {
					return err
				}
			}
			ch, ts, sendErr := e.Sink.Deliver(ctx, it.ev, route, th)
			if sendErr == nil {
				e.log().Info("sent", "event", it.ev.ID, "type", it.ev.Type, "ref", it.ev.Ref(), "route", route, "threaded", th.TS != "")
			}
			if stop, err := settle([]*item{it}, route, ch, ts, sendErr); stop || err != nil {
				return e.finish(ctx, rep, err)
			}
		}
	}
	return e.finish(ctx, rep, nil)
}

func (e *Engine) finish(ctx context.Context, rep *Report, err error) error {
	if err != nil {
		return err
	}
	if rep.SlackErr == nil { // Slack is answering: tidy up settled nudges too
		if err := e.strike(ctx, rep); err != nil {
			return err
		}
	}
	if rep.Backlog, err = e.DB.Backlog(ctx); err != nil {
		return err
	}
	rep.Held, err = e.DB.Held(ctx)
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

// pollReviewRequests finds open PRs awaiting the user's review and emits
// review_requested for each request it hasn't seen. The first time it ever
// runs it records what's already pending without notifying (unless a
// backfill window covers the request), so turning the feature on doesn't
// flood the DM.
func (e *Engine) pollReviewRequests(ctx context.Context, tx *state.Tx, rep *Report, floor, now time.Time) []event.Event {
	if !e.Config.MayNotify(event.ReviewRequested) {
		return nil
	}
	inited, err := tx.Get("review_requests_initialized")
	if err != nil {
		rep.Warnings = append(rep.Warnings, "review requests: "+err.Error())
		return nil
	}
	rrs, err := e.GitHub.ReviewRequests(ctx, e.Config.GitHub.User, e.Config.ReviewReq.IncludeTeams)
	if err != nil {
		rep.Warnings = append(rep.Warnings, "review requests: "+err.Error())
		rep.Errors = append(rep.Errors, err)
		rep.SourceFailed = true
		return nil
	}
	var out []event.Event
	for _, rr := range rrs {
		ref := rr.Repo + "#" + strconv.Itoa(rr.Number)
		known, prevAt, err := tx.ReviewRequest(rr.ID)
		if err != nil {
			rep.Warnings = append(rep.Warnings, ref+": "+err.Error())
			continue
		}
		at := rr.RequestedAt
		if at.IsZero() { // no timeline event: date it from when we first saw it
			at = prevAt
			if !known {
				at = now
			}
		}
		var fire bool
		switch {
		case !known && inited != "":
			fire = true
		case !known: // first run of this feature
			fire = !floor.IsZero() && !rr.RequestedAt.IsZero() && !rr.RequestedAt.Before(floor)
		case rr.RequestedAt.After(prevAt): // asked again while still pending
			fire = true
		}
		if fire {
			out = append(out, classify.ReviewRequestEvent(rr, at))
		}
		if err := tx.SetReviewRequest(rr.ID, ref, at, now); err != nil {
			rep.Warnings = append(rep.Warnings, ref+": "+err.Error())
		}
	}
	if err := tx.PruneReviewRequests(now); err != nil {
		rep.Warnings = append(rep.Warnings, err.Error())
	}
	if inited == "" {
		if err := tx.Set("review_requests_initialized", now.UTC().Format(time.RFC3339)); err != nil {
			rep.Warnings = append(rep.Warnings, err.Error())
		}
	}
	return out
}

// summarize adds the PR summary to a nudge about to be sent, once: the
// result, or the failure, is saved in the outbox payload, so a retry sends
// the same text without asking again. A failed summary only leaves the
// summary out. It runs here rather than in the cycle, so a slow agent
// holds no transaction open.
func (e *Engine) summarize(ctx context.Context, rep *Report, id string, ev *event.Event) error {
	m := e.Config.Maintainer
	if ev.Type != event.NeedsMaintainer || ev.Summarized || !m.Summary || e.Summarizer == nil {
		return nil
	}
	sctx, cancel := context.WithTimeout(ctx, m.SummaryTimeout.Duration)
	text, err := e.Summarizer.Summarize(sctx, ev.Repo, ev.Number, m.SummaryModel)
	cancel()
	if ctx.Err() != nil {
		return ctx.Err() // shutting down: try again next time
	}
	if err != nil {
		e.log().Warn("no summary for nudge", "ref", ev.Ref(), "err", err)
		rep.Warnings = append(rep.Warnings, ev.Ref()+": no summary: "+err.Error())
	} else {
		e.log().Info("summarized", "ref", ev.Ref(), "chars", len(text))
	}
	ev.Summary, ev.Summarized = text, true
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return e.DB.SetPayload(ctx, id, payload)
}

type requiredChecks struct {
	names []string
	err   error
	at    time.Time
}

// awaitingMaintainer is classify.AwaitingMaintainer, plus the one thing it
// can't see: a required check that hasn't appeared yet. GitHub creates a
// job only once the jobs it needs have finished, so until then a required
// job (say, a matrix's summary) leaves no trace on the PR. The names come
// from the repo's rules, cached for RequiredTTL, and are read only for a PR
// that would be nudged once they're known. Knowing them, checks that
// aren't required no longer hold the nudge while they run. If they can't
// be read (or the PR has too many checks to list), the PR waits for every
// check to finish instead. lookup false skips the names, for a nudge that
// no route would deliver anyway.
func (e *Engine) awaitingMaintainer(ctx context.Context, pr github.PR, lookup bool) (classify.Readiness, string) {
	rr := e.readyRules()
	if !lookup || pr.BaseRef == "" || pr.CheckNames == nil {
		return classify.AwaitingMaintainer(pr, rr)
	}
	// Only a PR that would be ready once the names are known is worth the
	// lookup; anything else holding it holds it either way.
	probe := pr
	probe.RequiredKnown = true
	if r, why := classify.AwaitingMaintainer(probe, rr); r != classify.Ready {
		return r, why
	}
	key := pr.Repo + "@" + pr.BaseRef
	e.reqMu.Lock()
	rc, ok := e.required[key]
	e.reqMu.Unlock()
	if !ok || e.Now().Sub(rc.at) >= RequiredTTL {
		rc.names, rc.err = e.GitHub.RequiredChecks(ctx, pr.Repo, pr.BaseRef)
		rc.at = e.Now()
		if rc.err != nil {
			e.log().Warn("can't read required checks; waiting for every check to finish", "repo", pr.Repo, "branch", pr.BaseRef, "err", rc.err)
		}
		e.reqMu.Lock()
		if e.required == nil {
			e.required = map[string]requiredChecks{}
		}
		e.required[key] = rc
		e.reqMu.Unlock()
	}
	if rc.err != nil {
		return classify.AwaitingMaintainer(pr, rr)
	}
	have := map[string]bool{}
	for _, n := range pr.CheckNames {
		have[n] = true
	}
	pr.MissingRequired = nil
	for _, n := range rc.names {
		if !have[n] {
			pr.MissingRequired = append(pr.MissingRequired, n)
		}
	}
	pr.RequiredKnown = true
	return classify.AwaitingMaintainer(pr, rr)
}

// pollReady checks the user's open PRs and emits ready_to_merge on the
// transition into ready. quietFirstSight suppresses PRs that are already
// ready the first time the notifier ever runs.
func (e *Engine) pollReady(ctx context.Context, tx *state.Tx, rep *Report, quietFirstSight bool, now time.Time) []event.Event {
	rr := e.readyRules()
	nudge := e.Config.MayNotify(event.NeedsMaintainer)
	prs, err := e.GitHub.MyOpenPRs(ctx, e.Config.GitHub.User, func(p github.PR) bool {
		return classify.NeedsDetail(p, rr) || (nudge && classify.MaybeAwaitingMaintainer(p))
	})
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
	if nudge {
		out = append(out, e.nudgeMaintainers(ctx, tx, rep, prs, quietFirstSight, now)...)
	}
	e.settleNudges(ctx, tx, rep, prs)
	return out
}

// nudgeMaintainers emits needs_maintainer for each of prs that waits only on
// an approval, at most once per [needs_maintainer] remind_after (once ever
// when that is 0). PRs already waiting the first time the feature runs (not
// just the notifier: it can be turned on later) are recorded without a
// nudge, so enabling it doesn't ping a channel about every old PR at once;
// they get the reminder after remind_after instead. A nudge that falls in
// its quiet hours waits for them to end, rather than joining the digest
// (digests mention no one, and the nudge would then remind at night too).
func (e *Engine) nudgeMaintainers(ctx context.Context, tx *state.Tx, rep *Report, prs []github.PR, quietFirstSight bool, now time.Time) []event.Event {
	const initKey = "needs_maintainer_initialized"
	if v, err := tx.Get(initKey); err != nil {
		rep.Warnings = append(rep.Warnings, "needs_maintainer: "+err.Error())
		return nil
	} else if v == "" {
		quietFirstSight = true
		if err := tx.Set(initKey, now.UTC().Format(time.RFC3339)); err != nil {
			rep.Warnings = append(rep.Warnings, err.Error())
		}
	}
	remind := e.Config.Maintainer.RemindAfter.Duration
	var out []event.Event
	for _, pr := range prs {
		ref := pr.Repo + "#" + strconv.Itoa(pr.Number)
		known, last, err := tx.LastNudge(pr.ID)
		if err != nil {
			rep.Warnings = append(rep.Warnings, ref+": "+err.Error())
			continue
		}
		ev := classify.NeedsMaintainerEvent(pr, e.Config.GitHub.User, e.Config.Maintainer.Ping(), e.Config.Maintainer.AuthorPing(), now)
		d := rules.Evaluate(e.Config, ev)
		// A nudge no route takes is dropped whatever the checks say, so
		// don't spend a rules lookup on it.
		r, why := e.awaitingMaintainer(ctx, pr, d.Notify && len(d.Route) > 0)
		due := !known || (remind > 0 && now.Sub(last) >= remind)
		switch {
		case r == classify.Ready && due && !(quietFirstSight && !known):
			if q := d.Quiet; !q.Off() {
				if quiet, end := q.Window(now); quiet {
					// Not now: a held nudge would land in a digest, unpinged.
					// Record nothing, so the first poll after end sends it.
					e.log().Debug("nudge deferred by quiet hours", "pr", ref, "until", end)
					if !known {
						continue
					}
					break
				}
			}
			out = append(out, ev)
			last = now
		case r == classify.Ready && !known: // first run: remember, stay quiet
			last = now
		case !known:
			continue // never nudged: nothing to remember
		default:
			e.log().Debug("not nudging", "pr", ref, "why", why, "due", due)
		}
		if err := tx.SetNudge(pr.ID, ref, last, now); err != nil {
			rep.Warnings = append(rep.Warnings, ref+": "+err.Error())
		}
	}
	if err := tx.PruneNudges(now); err != nil {
		rep.Warnings = append(rep.Warnings, err.Error())
	}
	return out
}

// pollMerged finds the user's PRs merged since the last poll (less
// MergedOverlap) and emits a merged event for each. On the feature's first
// run it only sets the watermark, unless a backfill floor asks for history.
// Merges by the user themself are dropped like their other actions
// (ignore_self), except ones GitHub made later through auto-merge or a merge
// queue they turned on (GitHub credits those to the user, but they're news),
// and all of them with [merged] include_self.
func (e *Engine) pollMerged(ctx context.Context, tx *state.Tx, rep *Report, floor, now time.Time) []event.Event {
	if !e.Config.MayNotify(event.Merged) {
		return nil
	}
	since, err := tx.GetTime("merged_since")
	if err != nil {
		rep.Warnings = append(rep.Warnings, "merged PRs: "+err.Error())
		return nil
	}
	// The overlap never reaches back before the feature started, or merges
	// from just before then would fire on its second run.
	start, err := tx.GetTime("merged_start")
	if err != nil {
		rep.Warnings = append(rep.Warnings, "merged PRs: "+err.Error())
		return nil
	}
	if !since.IsZero() {
		since = since.Add(-MergedOverlap)
		if since.Before(start) {
			since = start
		}
	}
	if !floor.IsZero() && (since.IsZero() || floor.Before(since)) {
		since = floor
	}
	if since.IsZero() { // first run, no backfill: start watching from now
		for _, k := range []string{"merged_start", "merged_since"} {
			if err := tx.SetTime(k, now); err != nil {
				rep.Warnings = append(rep.Warnings, err.Error())
			}
		}
		return nil
	}
	merges, err := e.GitHub.MergedPRs(ctx, e.Config.GitHub.User, since)
	if err != nil {
		rep.Warnings = append(rep.Warnings, "merged PRs: "+err.Error())
		rep.Errors = append(rep.Errors, err)
		rep.SourceFailed = true
		return nil
	}
	var out []event.Event
	for _, m := range merges {
		ev := classify.MergedEvent(m)
		if strings.EqualFold(m.MergedBy, e.Config.GitHub.User) {
			if e.Config.IgnoreSelf() && m.Via == "" && !e.Config.Merged.IncludeSelf {
				continue
			}
			ev.Actor = "" // "was merged", not "@me merged"
		}
		out = append(out, ev)
	}
	if err := tx.SetTime("merged_since", now); err != nil {
		rep.Warnings = append(rep.Warnings, err.Error())
	}
	return out
}
