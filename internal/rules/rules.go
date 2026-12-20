// Package rules decides, per event, whether to notify and where.
package rules

import (
	"slices"
	"strings"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/config"
	"github.com/jflowers/gh-slack-notify/internal/event"
)

// Decision is the outcome of evaluating the config against one event.
type Decision struct {
	Notify  bool
	Route   []string
	Matched []string           // names of the rules that matched, in order
	Reason  string             // why the event is muted; empty when Notify is true
	Quiet   *config.QuietHours // quiet hours in force for this event (nil/empty: none)

	// HeldUntil is set by the engine, not the rules, when quiet hours hold
	// the event for a digest sent at this time.
	HeldUntil time.Time
}

// Evaluate starts from [defaults], applies every matching rule in order (the
// last matching rule wins per field), then applies the author ignore list.
func Evaluate(c *config.Config, e event.Event) Decision {
	d := Decision{Route: c.Defaults.Route, Quiet: c.Defaults.QuietHours}
	ignore := c.Defaults.IgnoreAuthors
	d.Notify = slices.Contains(c.Defaults.Events, e.Type)
	if !d.Notify {
		d.Reason = "event type not in defaults.events"
	}

	for i, r := range c.Rules {
		if !matches(r.Match, e) {
			continue
		}
		name := c.RuleName(i)
		d.Matched = append(d.Matched, name)
		if r.Then.Notify != nil {
			d.Notify = *r.Then.Notify
			if d.Notify {
				d.Reason = ""
			} else {
				d.Reason = "muted by " + name
			}
		}
		if r.Then.Route != nil {
			d.Route = *r.Then.Route
		}
		if r.Then.IgnoreAuthors != nil {
			ignore = *r.Then.IgnoreAuthors
		}
		if r.Then.QuietHours != nil {
			d.Quiet = r.Then.QuietHours
		}
	}

	if d.Notify && e.Actor != "" && config.AnyGlob(ignore, e.Actor) {
		d.Notify = false
		d.Reason = "author " + e.Actor + " is ignored"
	}
	if d.Notify && len(d.Route) == 0 {
		d.Notify = false
		d.Reason = "route is empty"
	}
	return d
}

func matches(m config.Match, e event.Event) bool {
	if len(m.Orgs) > 0 && !config.AnyGlob(m.Orgs, e.Owner()) {
		return false
	}
	if len(m.Repos) > 0 && !config.AnyGlob(m.Repos, e.Repo) {
		return false
	}
	if len(m.Events) > 0 && !slices.Contains(m.Events, e.Type) {
		return false
	}
	if m.Kind != "" && m.Kind != e.Kind {
		return false
	}
	if len(m.Authors) > 0 && (e.Actor == "" || !config.AnyGlob(m.Authors, e.Actor)) {
		return false
	}
	if len(m.Labels) > 0 && !anyLabel(m.Labels, e.Labels) {
		return false
	}
	if m.Draft != nil && *m.Draft != e.Draft {
		return false
	}
	if len(m.Titles) > 0 && !config.AnyGlob(m.Titles, e.Title) {
		return false
	}
	return true
}

func anyLabel(want, have []string) bool {
	for _, w := range want {
		for _, h := range have {
			if strings.EqualFold(w, h) {
				return true
			}
		}
	}
	return false
}
