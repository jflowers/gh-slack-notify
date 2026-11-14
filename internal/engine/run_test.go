package engine

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRunWaitsBacksOffAndReloads(t *testing.T) {
	h := newHarness(t, baseCfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var waits []time.Duration
	reloads := 0
	cycles := 0
	hooks := RunHooks{
		Apply: func() error {
			reloads++
			if reloads == 2 {
				return errors.New("bad toml")
			}
			h.e.Config.GitHub.PollInterval.Duration = 2 * time.Minute
			return nil
		},
		After: func(context.Context, Report, error, int) { cycles++ },
		Sleep: func(_ context.Context, d time.Duration, _ <-chan struct{}) bool {
			waits = append(waits, d)
			h.advance(d)
			switch len(waits) {
			case 1:
				h.gh.Errs["notifications"] = errors.New("502")
			case 3:
				delete(h.gh.Errs, "notifications")
			case 4:
				return true // SIGHUP: reload succeeds
			case 5:
				return true // SIGHUP: reload fails, old config stays
			case 6:
				cancel()
			}
			return false
		},
	}
	if err := h.e.Run(ctx, hooks); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{
		time.Minute,     // healthy: poll_interval
		time.Minute,     // first failure: backoff 30s < poll interval
		time.Minute,     // second failure: backoff 1m
		time.Minute,     // recovered
		2 * time.Minute, // after the successful reload
		2 * time.Minute, // the failed reload kept it
	}
	if len(waits) != len(want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
	for i := range want {
		if waits[i] != want[i] {
			t.Errorf("wait %d = %v, want %v (all: %v)", i, waits[i], want[i], waits)
		}
	}
	if reloads != 2 || cycles != 6 {
		t.Errorf("reloads %d cycles %d", reloads, cycles)
	}
}

func TestRunBackoffGrows(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.gh.Errs["notifications"] = errors.New("502")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	h.e.Run(ctx, RunHooks{Sleep: func(_ context.Context, d time.Duration, _ <-chan struct{}) bool {
		waits = append(waits, d)
		if len(waits) == 7 {
			cancel()
		}
		return false
	}})
	if waits[2] != 2*time.Minute || waits[6] != MaxBackoff {
		t.Fatalf("backoff should grow to %v: %v", MaxBackoff, waits)
	}
}
