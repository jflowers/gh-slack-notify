// Package health is the daemon's self-reporting: a heartbeat ping for a
// dead-man's switch, and Slack DMs about problems a human has to fix.
package health

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/engine"
	"github.com/jflowers/gh-slack-notify/internal/github"
)

// AlertEvery limits alerts to one per kind in this window.
const AlertEvery = time.Hour

// DownAfter is how many failed cycles in a row count as "GitHub is down"
// (with backoff that's roughly 5 minutes of failures).
const DownAfter = 5

// Monitor watches cycle reports. Its funcs are read on every call, so a
// config reload takes effect at once.
type Monitor struct {
	HeartbeatURL func() string
	AlertsOn     func() bool
	// Notify DMs the user. It may fail (Slack itself may be the problem);
	// the alert is then only logged.
	Notify func(ctx context.Context, text string) error
	// Describe turns a delivery error into a hint ("invite the bot …").
	Describe func(error) string

	HTTP *http.Client
	Now  func() time.Time
	Log  *slog.Logger

	last map[string]time.Time
}

func (m *Monitor) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Monitor) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

// Cycle handles one cycle's outcome: heartbeat if healthy, alerts if not.
func (m *Monitor) Cycle(ctx context.Context, rep engine.Report, err error, failures int) {
	if err == nil && !rep.SourceFailed && rep.SlackErr == nil {
		m.beat(ctx)
	}
	if err != nil && failures >= 3 {
		m.alert(ctx, "cycle", fmt.Sprintf("Polling has failed %d times in a row: %v", failures, err))
	}
	for _, e := range rep.Errors {
		switch {
		case github.IsUnauthorized(e):
			m.alert(ctx, "github-auth", "GitHub rejected the token (401). It may have expired or been revoked; install a new github-token.")
		case github.IsSSO(e):
			m.alert(ctx, "github-sso", "The GitHub token isn't authorized for an org's SAML SSO, so some activity is invisible: "+e.Error())
		}
	}
	if rep.SourceFailed && failures >= DownAfter {
		m.alert(ctx, "github-down", fmt.Sprintf("Reading GitHub has failed %d cycles in a row; latest: %s", failures, firstOr(rep.Warnings, "unknown error")))
	}
	routes := map[string]error{}
	for _, d := range rep.Dropped {
		routes[d.Route] = d.Err
	}
	keys := make([]string, 0, len(routes))
	for r := range routes {
		keys = append(keys, r)
	}
	sort.Strings(keys)
	for _, r := range keys {
		desc := routes[r].Error()
		if m.Describe != nil {
			desc = m.Describe(routes[r])
		}
		m.alert(ctx, "route:"+r, fmt.Sprintf("Couldn't post to `%s`, so messages for it are being dropped: %s", r, desc))
	}
}

// ReloadFailed reports a config that didn't load on SIGHUP.
func (m *Monitor) ReloadFailed(ctx context.Context, err error) {
	m.alert(ctx, "config", "The new config didn't load, so the previous one is still in force: "+err.Error())
}

func (m *Monitor) beat(ctx context.Context) {
	if m.HeartbeatURL == nil {
		return
	}
	u := m.HeartbeatURL()
	if u == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		m.log().Warn("heartbeat", "err", err)
		return
	}
	hc := m.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		m.log().Warn("heartbeat failed", "err", err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		m.log().Warn("heartbeat failed", "status", resp.StatusCode)
	}
}

func (m *Monitor) alert(ctx context.Context, kind, text string) {
	m.log().Error("alert", "kind", kind, "msg", text)
	if m.AlertsOn != nil && !m.AlertsOn() || m.Notify == nil {
		return
	}
	now := m.now()
	if t, ok := m.last[kind]; ok && now.Sub(t) < AlertEvery {
		return
	}
	if m.last == nil {
		m.last = map[string]time.Time{}
	}
	m.last[kind] = now
	if err := m.Notify(ctx, "⚠️ gh-slack-notify: "+text); err != nil {
		m.log().Warn("couldn't send alert DM", "kind", kind, "err", err)
	}
}

func firstOr(ss []string, def string) string {
	if len(ss) > 0 {
		return strings.TrimSpace(ss[0])
	}
	return def
}
