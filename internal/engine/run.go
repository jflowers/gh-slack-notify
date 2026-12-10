package engine

import (
	"context"
	"time"
)

// RunHooks connect the daemon loop to its process.
type RunHooks struct {
	// Reload fires when the config should be re-read (SIGHUP).
	Reload <-chan struct{}
	// Apply re-reads the config and swaps it into the engine. It runs on the
	// loop's goroutine between cycles, so it may replace Config and the sink's
	// settings without locking. On error the old config stays in force.
	Apply func() error
	// After is called with each cycle's report and its consecutive-failure
	// count (heartbeats and alerts hang off this).
	After func(ctx context.Context, rep Report, err error, failures int)
	// ReloadFailed is called when Apply fails.
	ReloadFailed func(ctx context.Context, err error)
	// Sleep waits d or until ctx ends or reload fires; tests replace it.
	Sleep func(ctx context.Context, d time.Duration, reload <-chan struct{}) (reloaded bool)
	// Requests is how often to look for nudges asked for by hand while
	// waiting between polls (HandleNudgeRequests); 0 never looks.
	Requests time.Duration
}

// Run polls until ctx ends. It waits poll_interval between cycles (longer
// if GitHub's X-Poll-Interval asks), backs off exponentially up to
// MaxBackoff while GitHub or the state database keeps failing, and re-reads
// the config when Reload fires.
func (e *Engine) Run(ctx context.Context, h RunHooks) error {
	sleep := h.Sleep
	if sleep == nil {
		sleep = sleepOrReload
	}
	failures := 0
	for ctx.Err() == nil {
		rep, err := e.Cycle(ctx, Options{})
		if ctx.Err() != nil {
			return nil
		}
		e.logCycle(rep, err)
		if err != nil || rep.SourceFailed {
			failures++
		} else {
			failures = 0
		}
		if h.After != nil {
			h.After(ctx, rep, err, failures)
		}

		wait := max(e.Config.GitHub.PollInterval.Duration, rep.PollInterval)
		if failures > 0 {
			wait = max(wait, backoff(failures-1))
		}
		if e.idle(ctx, wait, h, sleep) && h.Apply != nil {
			if err := h.Apply(); err != nil {
				e.log().Error("config reload failed; keeping the previous config", "err", err)
				if h.ReloadFailed != nil {
					h.ReloadFailed(ctx, err)
				}
			} else {
				e.log().Info("config reloaded", "rules", len(e.Config.Rules))
			}
		}
	}
	return nil
}

// idle waits d between polls, or until ctx ends or a reload fires
// (reloaded). With h.Requests set it wakes that often to send the nudges
// asked for by hand, so one goes out within seconds, not a poll later.
func (e *Engine) idle(ctx context.Context, d time.Duration, h RunHooks,
	sleep func(context.Context, time.Duration, <-chan struct{}) bool) (reloaded bool) {
	if h.Requests <= 0 {
		return sleep(ctx, d, h.Reload)
	}
	end := e.Now().Add(d)
	for ctx.Err() == nil {
		left := end.Sub(e.Now())
		if left <= 0 {
			return false
		}
		if sleep(ctx, min(left, h.Requests), h.Reload) {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if err := e.HandleNudgeRequests(ctx); err != nil && ctx.Err() == nil {
			e.log().Error("nudges asked for by hand failed", "err", err)
		}
	}
	return false
}

func (e *Engine) logCycle(rep Report, err error) {
	l := e.log()
	if err != nil {
		l.Error("cycle failed", "err", err)
		return
	}
	sent, muted := 0, 0
	for _, o := range rep.Outcomes {
		if o.Decision.Notify {
			sent++
		} else {
			muted++
		}
	}
	l.Debug("cycle", "threads", rep.Threads, "not_modified", rep.NotModified, "prs", rep.PRs,
		"new", sent, "muted", muted, "delivered", rep.Delivered, "backlog", rep.Backlog)
	for _, w := range rep.Warnings {
		l.Warn(w)
	}
	if rep.SlackErr != nil {
		l.Error("slack delivery failing; events are queued", "err", rep.SlackErr, "backlog", rep.Backlog)
	}
}

func sleepOrReload(ctx context.Context, d time.Duration, reload <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return false
	case <-reload:
		return true
	}
}
