package health

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/engine"
	"github.com/jflowers/gh-slack-notify/internal/github"
)

type rig struct {
	m     *Monitor
	beats int
	sent  []string
	now   time.Time
}

func newRig(t *testing.T) *rig {
	r := &rig{now: time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { r.beats++ }))
	t.Cleanup(srv.Close)
	r.m = &Monitor{
		HeartbeatURL: func() string { return srv.URL },
		AlertsOn:     func() bool { return true },
		Notify:       func(_ context.Context, s string) error { r.sent = append(r.sent, s); return nil },
		Now:          func() time.Time { return r.now },
	}
	return r
}

func TestHeartbeatOnlyWhenHealthy(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.m.Cycle(ctx, engine.Report{}, nil, 0)
	r.m.Cycle(ctx, engine.Report{SourceFailed: true}, nil, 1)
	r.m.Cycle(ctx, engine.Report{SlackErr: errors.New("down")}, nil, 0)
	r.m.Cycle(ctx, engine.Report{}, errors.New("db locked"), 1)
	if r.beats != 1 {
		t.Fatalf("beats = %d, want 1", r.beats)
	}
}

func TestAlertsAreRateLimitedPerKind(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	unauth := &github.APIError{Status: 401, Path: "/notifications", Message: "Bad credentials"}
	gone := engine.RouteError{Route: "#gone", Err: errors.New("not_in_channel")}
	rep := engine.Report{Errors: []error{unauth}, Dropped: []engine.RouteError{gone, gone}}

	r.m.Cycle(ctx, rep, nil, 0)
	if len(r.sent) != 2 || !strings.Contains(r.sent[0], "401") || !strings.Contains(r.sent[1], "#gone") {
		t.Fatalf("want one auth and one route alert: %q", r.sent)
	}
	r.now = r.now.Add(30 * time.Minute)
	r.m.Cycle(ctx, rep, nil, 0)
	if len(r.sent) != 2 {
		t.Fatalf("repeated within the hour: %q", r.sent)
	}
	r.now = r.now.Add(31 * time.Minute)
	r.m.Cycle(ctx, rep, nil, 0)
	if len(r.sent) != 4 {
		t.Fatalf("should alert again after an hour: %q", r.sent)
	}
}

func TestGitHubDownNeedsAStreak(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	rep := engine.Report{SourceFailed: true, Warnings: []string{"notifications: 502"}}
	for f := 1; f < DownAfter; f++ {
		r.m.Cycle(ctx, rep, nil, f)
	}
	if len(r.sent) != 0 {
		t.Fatalf("a short blip shouldn't alert: %q", r.sent)
	}
	r.m.Cycle(ctx, rep, nil, DownAfter)
	if len(r.sent) != 1 || !strings.Contains(r.sent[0], "notifications: 502") {
		t.Fatalf("got %q", r.sent)
	}
}

func TestAlertsOff(t *testing.T) {
	r := newRig(t)
	r.m.AlertsOn = func() bool { return false }
	r.m.ReloadFailed(context.Background(), errors.New("bad toml"))
	if len(r.sent) != 0 {
		t.Fatalf("alerts disabled but sent %q", r.sent)
	}
}
