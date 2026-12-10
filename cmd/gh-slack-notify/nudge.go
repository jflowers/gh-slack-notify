package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/config"
	"github.com/jflowers/gh-slack-notify/internal/engine"
	"github.com/jflowers/gh-slack-notify/internal/state"
)

// NudgeStatus is `nudge --status --json`: what the notifier knows about
// one PR's nudges. gh-hud reads it, so fields are only ever added.
type NudgeStatus struct {
	Ref string `json:"ref"`
	// Routes are where a nudge would go now; Unrouted says why none.
	Routes   []string `json:"routes"`
	Unrouted string   `json:"unrouted,omitempty"`
	// LastNudged is when a nudge last reached a route, within the
	// HistoryDays the notifier keeps; absent if none.
	LastNudged  *time.Time `json:"last_nudged,omitempty"`
	LastRoutes  []string   `json:"last_routes,omitempty"`
	LastByHand  bool       `json:"last_by_hand,omitempty"`
	Nudges      int        `json:"nudges"`
	HistoryDays int        `json:"history_days"`
	// Requested: a nudge asked for by hand waits for the daemon. Queued:
	// one waits in the outbox, Slack failing (QueuedError).
	Requested   bool   `json:"requested,omitempty"`
	Queued      bool   `json:"queued,omitempty"`
	QueuedError string `json:"queued_error,omitempty"`
	// NextReminder is the soonest the daemon would nudge again on its own,
	// and then only while the PR waits on nothing but an approval.
	NextReminder *time.Time `json:"next_reminder,omitempty"`
	RemindAfter  string     `json:"remind_after,omitempty"`
	ConfigError  string     `json:"config_error,omitempty"`
}

// NudgeResult is `nudge --json`: how a nudge asked for by hand went.
// State is "sent", "queued" (in the outbox, Slack failing), "open" (the
// daemon hasn't picked it up yet) or "failed" (Error says why).
type NudgeResult struct {
	Ref    string     `json:"ref"`
	State  string     `json:"state"`
	Error  string     `json:"error,omitempty"`
	SentAt *time.Time `json:"sent_at,omitempty"`
	Routes []string   `json:"routes,omitempty"`
}

// cmdNudge asks the daemon to nudge the maintainers about a PR now, or
// with --status says when it was last nudged. It needs no tokens, only
// the state database and the config, so it works over ssh on the server
// beside the service that holds them.
func cmdNudge(ctx context.Context, g globals, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("nudge", flag.ContinueOnError)
	status := fs.Bool("status", false, "only say when the PR was last nudged")
	asJSON := fs.Bool("json", false, "print JSON")
	wait := fs.Duration("wait", time.Minute, "how long to wait for the daemon to send it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: nudge [--status] [--json] [--wait 60s] <github-pr-url | owner/repo#N>")
	}
	repo, n, err := parseThreadURL(fs.Arg(0))
	if err != nil {
		return err
	}
	ref := fmt.Sprintf("%s#%d", repo, n)
	cfg, cfgErr := config.Load(configPath(g))
	p := g.statePath
	if p == "" {
		p = state.DefaultPath()
	}
	db, err := state.Open(p)
	if err != nil {
		return fmt.Errorf("state %s: %w", p, err)
	}
	defer db.Close()

	if *status {
		st, err := nudgeStatus(ctx, db, cfg, cfgErr, ref, time.Now())
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(out, st)
		}
		printNudgeStatus(out, st)
		return nil
	}

	if cfgErr == nil {
		if _, why := engine.NudgeRoutes(cfg, repo); why != "" {
			return finishNudge(out, *asJSON, NudgeResult{Ref: ref, State: state.ReqFailed, Error: why})
		}
	}
	deadline := time.Now().Add(*wait)
	var id int64
	// The daemon's poll holds the database's write lock while it reads
	// GitHub, which can outlast SQLite's busy timeout.
	for {
		id, err = db.AddNudgeRequest(ctx, ref, time.Now())
		if err == nil || !busy(err) || time.Now().After(deadline) {
			break
		}
		if !pause(ctx, time.Second) {
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	var r state.NudgeRequest
	for {
		if r, err = db.NudgeRequest(ctx, id); err != nil && !busy(err) {
			return err
		}
		if err == nil && (r.State == state.ReqSent || r.State == state.ReqFailed) || time.Now().After(deadline) {
			break
		}
		if !pause(ctx, 500*time.Millisecond) {
			return ctx.Err()
		}
	}
	res := NudgeResult{Ref: ref, State: r.State, Error: r.Error, Routes: r.Routes}
	if res.State == "" {
		res.State = state.ReqOpen
	}
	if !r.SentAt.IsZero() {
		res.SentAt = &r.SentAt
	}
	return finishNudge(out, *asJSON, res)
}

func nudgeStatus(ctx context.Context, db *state.DB, cfg *config.Config, cfgErr error, ref string, now time.Time) (NudgeStatus, error) {
	h, err := db.NudgeHistory(ctx, ref)
	if err != nil {
		return NudgeStatus{}, err
	}
	st := NudgeStatus{
		Ref: ref, Routes: []string{}, Nudges: h.Count, HistoryDays: int(engine.Retention / (24 * time.Hour)),
		LastRoutes: h.LastRoutes, LastByHand: h.LastByHand,
		Requested: h.Requested, Queued: h.Queued, QueuedError: h.QueuedError,
	}
	if !h.Last.IsZero() {
		st.LastNudged = &h.Last
	}
	if cfgErr != nil {
		st.ConfigError = cfgErr.Error()
		return st, nil
	}
	repo, _, _ := engine.SplitRef(ref)
	routes, why := engine.NudgeRoutes(cfg, repo)
	if routes != nil {
		st.Routes = routes
	}
	st.Unrouted = why
	if remind := cfg.Maintainer.RemindAfter.Duration; remind > 0 && why == "" {
		st.RemindAfter = remind.String()
		if !h.Clock.IsZero() {
			next := h.Clock.Add(remind)
			if next.Before(now) {
				next = now
			}
			st.NextReminder = &next
		}
	}
	return st, nil
}

func printNudgeStatus(out io.Writer, st NudgeStatus) {
	if st.LastNudged == nil {
		fmt.Fprintf(out, "%s: not nudged in the last %d days\n", st.Ref, st.HistoryDays)
	} else {
		how := ""
		if st.LastByHand {
			how = ", by hand"
		}
		fmt.Fprintf(out, "%s: last nudged %s (%s ago) to %s%s; %d nudge(s) in the last %d days\n", st.Ref,
			st.LastNudged.Local().Format("Mon Jan 2 15:04"), time.Since(*st.LastNudged).Round(time.Minute),
			strings.Join(st.LastRoutes, ", "), how, st.Nudges, st.HistoryDays)
	}
	switch {
	case st.ConfigError != "":
		fmt.Fprintln(out, "config:", st.ConfigError)
	case st.Unrouted != "":
		fmt.Fprintln(out, "can't nudge:", st.Unrouted)
	default:
		fmt.Fprintln(out, "a nudge goes to", strings.Join(st.Routes, ", "))
	}
	if st.Requested {
		fmt.Fprintln(out, "a nudge asked for by hand waits for the daemon")
	}
	if st.Queued {
		fmt.Fprintln(out, "a nudge waits in the outbox:", st.QueuedError)
	}
	if st.NextReminder != nil {
		fmt.Fprintf(out, "next automatic reminder no sooner than %s, if it still waits only on an approval\n",
			st.NextReminder.Local().Format("Mon Jan 2 15:04"))
	}
}

func finishNudge(out io.Writer, asJSON bool, r NudgeResult) error {
	if asJSON {
		return writeJSON(out, r)
	}
	switch r.State {
	case state.ReqSent:
		fmt.Fprintf(out, "nudged the maintainers about %s (%s)\n", r.Ref, strings.Join(r.Routes, ", "))
	case state.ReqQueued:
		fmt.Fprintf(out, "the nudge about %s is queued; Slack: %s\n", r.Ref, r.Error)
	case state.ReqOpen:
		fmt.Fprintf(out, "asked for a nudge about %s, but the daemon hasn't picked it up yet; is gh-slack-notify run going?\n", r.Ref)
	default:
		return fmt.Errorf("can't nudge %s: %s", r.Ref, r.Error)
	}
	return nil
}

func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// busy reports whether SQLite gave up waiting for a lock.
func busy(err error) bool {
	s := err.Error()
	return strings.Contains(s, "SQLITE_BUSY") || strings.Contains(s, "database is locked")
}

func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
