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
	// After is called with each cycle's report (heartbeats arrive in M3).
	After func(Report, error)
	// Sleep waits d or until ctx ends or reload fires; tests replace it.
	Sleep func(ctx context.Context, d time.Duration, reload <-chan struct{}) (reloaded bool)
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
		if h.After != nil {
			h.After(rep, err)
		}

		wait := max(e.Config.GitHub.PollInterval.Duration, rep.PollInterval)
		if err != nil || rep.SourceFailed {
			failures++
			wait = max(wait, backoff(failures-1))
		} else {
			failures = 0
		}
		if sleep(ctx, wait, h.Reload) && h.Apply != nil {
			if err := h.Apply(); err != nil {
				e.log().Error("config reload failed; keeping the previous config", "err", err)
			} else {
				e.log().Info("config reloaded", "rules", len(e.Config.Rules))
			}
		}
	}
	return nil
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
