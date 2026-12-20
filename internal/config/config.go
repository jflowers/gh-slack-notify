// Package config loads and validates the notifier's TOML configuration.
package config

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/jflowers/gh-slack-notify/internal/event"
)

// Config is the whole config file. It holds no secrets.
type Config struct {
	GitHub       GitHub       `toml:"github"`
	Slack        Slack        `toml:"slack"`
	Defaults     Defaults     `toml:"defaults"`
	ReadyToMerge ReadyToMerge `toml:"ready_to_merge"`
	Health       Health       `toml:"health"`
	ReviewReq    ReviewReq    `toml:"review_requested"`
	Merged       Merged       `toml:"merged"`
	Maintainer   Maintainer   `toml:"needs_maintainer"`
	Rules        []Rule       `toml:"rule"`
}

// ReviewReq tunes review_requested events.
type ReviewReq struct {
	// IncludeTeams also fires when a team you're in is requested (e.g. by
	// CODEOWNERS), not just you. Off by default: usually noisy. Needs the
	// read:org scope on the GitHub token, to read team names.
	IncludeTeams bool `toml:"include_teams"`
}

// Merged tunes merged events.
type Merged struct {
	// IncludeSelf also fires for merges GitHub credits to you (you clicked
	// merge, or an agent or script using your account did). Off by default:
	// ignore_self drops them, except auto-merge and merge-queue merges.
	IncludeSelf bool `toml:"include_self"`
}

// Maintainer tunes needs_maintainer events: the nudge asking maintainers to
// approve one of my PRs that waits on nothing else.
type Maintainer struct {
	// MentionGroup is the Slack user group ID (S…) to ping, e.g. the ID of
	// @fullsend-maintainers. Without it the message names MentionName but
	// pings nobody.
	MentionGroup string `toml:"mention_group"`
	// MentionName is the group's handle without the @, shown as the
	// mention's label and in plain-text fallbacks (default "maintainers").
	MentionName string `toml:"mention_name"`
	// AuthorSlackID is my member ID in the workspace the nudge goes to
	// (U… or W…). The nudge mentions me, so I'm notified and follow any
	// thread the maintainers start under it.
	AuthorSlackID string `toml:"author_slack_id"`
	// RemindAfter is the least time between two nudges for the same PR,
	// even if it leaves and re-enters the waiting state (default 24h).
	RemindAfter Duration `toml:"remind_after"`
	// Summary adds a short AI summary of the PR to each nudge, from one
	// call to an OpenAI-compatible chat completions API; its key is the
	// secret summary-api-key. A call that fails or times out leaves the
	// summary out; the nudge still goes.
	Summary bool `toml:"summary"`
	// SummaryModel is the API's model ID; required with summary.
	SummaryModel string `toml:"summary_model"`
	// SummaryAPIURL is the API's base URL (default EnMaaS,
	// https://api.enmaas.devshift.net/v1); /chat/completions is added.
	SummaryAPIURL string `toml:"summary_api_url"`
	// SummaryTimeout bounds one summary (default 2m).
	SummaryTimeout Duration `toml:"summary_timeout"`
}

// Ping is the Slack markup that mentions the maintainers.
func (m Maintainer) Ping() string {
	if m.MentionGroup == "" {
		return "@" + m.MentionName
	}
	return "<!subteam^" + m.MentionGroup + "|@" + m.MentionName + ">"
}

// AuthorPing is the Slack markup that mentions me in a nudge, or "".
func (m Maintainer) AuthorPing() string {
	if m.AuthorSlackID == "" {
		return ""
	}
	return "<@" + m.AuthorSlackID + ">"
}

// Health is how the daemon reports on itself.
type Health struct {
	// HeartbeatURL is pinged (GET) after every fully healthy cycle; a
	// dead-man's switch such as a healthchecks.io check URL.
	HeartbeatURL string `toml:"heartbeat_url"`
	// Alerts DMs slack.dm_user about problems a human must fix (bad token,
	// SSO, a channel the bot can't post to), at most once per kind per hour.
	Alerts *bool `toml:"alerts"`
}

// AlertsOn reports whether error DMs are enabled (default true).
func (c *Config) AlertsOn() bool { return c.Health.Alerts == nil || *c.Health.Alerts }

type GitHub struct {
	User         string   `toml:"user"`
	PollInterval Duration `toml:"poll_interval"`
	APIURL       string   `toml:"api_url"` // default https://api.github.com
}

type Slack struct {
	DMUser string `toml:"dm_user"`
	// ThreadByItem posts every later event for the same issue/PR as a reply
	// under the first message about it, per destination.
	ThreadByItem bool `toml:"thread_by_item"`
}

type Defaults struct {
	Events        []event.Type `toml:"events"`
	Route         []string     `toml:"route"`
	IgnoreAuthors []string     `toml:"ignore_authors"`
	IgnoreSelf    *bool        `toml:"ignore_self"`
	QuietHours    *QuietHours  `toml:"quiet_hours"`
}

type ReadyToMerge struct {
	RequireApproval *bool `toml:"require_approval"`
	RequireChecks   *bool `toml:"require_checks"`
}

// Rule is one [[rule]] block: when Match matches an event, Then is applied.
type Rule struct {
	Name  string `toml:"name"`
	Match Match  `toml:"match"`
	Then  Then   `toml:"then"`
}

// Match fields are optional; every field that is set must match.
type Match struct {
	Orgs    []string     `toml:"orgs"`
	Repos   []string     `toml:"repos"`
	Events  []event.Type `toml:"events"`
	Kind    event.Kind   `toml:"kind"`
	Authors []string     `toml:"authors"`
	Labels  []string     `toml:"labels"`
	Draft   *bool        `toml:"draft"`
	// Titles are globs on the issue/PR title, e.g. "chore(dewey): *".
	Titles []string `toml:"titles"`
}

// Then fields are optional; a nil field leaves the current value alone.
type Then struct {
	Notify        *bool     `toml:"notify"`
	Route         *[]string `toml:"route"`
	IgnoreAuthors *[]string `toml:"ignore_authors"`
	// QuietHours replaces the active quiet hours; an empty table
	// (quiet_hours = {}) turns them off for matching events.
	QuietHours *QuietHours `toml:"quiet_hours"`
}

// Duration is a time.Duration that decodes from a TOML string like "60s".
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// IgnoreSelf reports whether the user's own actions are dropped (default true).
func (c *Config) IgnoreSelf() bool { return c.Defaults.IgnoreSelf == nil || *c.Defaults.IgnoreSelf }

// RequireApproval reports the ready_to_merge approval requirement (default true).
func (c *Config) RequireApproval() bool {
	return c.ReadyToMerge.RequireApproval == nil || *c.ReadyToMerge.RequireApproval
}

// RequireChecks reports the ready_to_merge checks requirement (default true).
func (c *Config) RequireChecks() bool {
	return c.ReadyToMerge.RequireChecks == nil || *c.ReadyToMerge.RequireChecks
}

// RuleName returns a display name for rule i.
func (c *Config) RuleName(i int) string {
	if n := c.Rules[i].Name; n != "" {
		return n
	}
	return fmt.Sprintf("rule #%d", i+1)
}

// Load reads, defaults and validates the config at path.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(string(b))
}

// Parse decodes, defaults and validates config text. Unknown keys are errors,
// so a typo never silently disables a rule.
func Parse(text string) (*Config, error) {
	var c Config
	md, err := toml.Decode(text, &c)
	if err != nil {
		return nil, err
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("unknown config keys: %s", strings.Join(keys, ", "))
	}
	if !md.IsDefined("defaults", "events") {
		c.Defaults.Events = append([]event.Type(nil), event.AllTypes...)
	}
	if !md.IsDefined("defaults", "route") {
		c.Defaults.Route = []string{"dm"}
	}
	if !md.IsDefined("defaults", "ignore_authors") {
		c.Defaults.IgnoreAuthors = []string{"*[bot]"}
	}
	if c.GitHub.PollInterval.Duration == 0 {
		c.GitHub.PollInterval.Duration = 60 * time.Second
	}
	if c.Maintainer.MentionName == "" {
		c.Maintainer.MentionName = "maintainers"
	}
	c.Maintainer.MentionName = strings.TrimPrefix(c.Maintainer.MentionName, "@")
	if !md.IsDefined("needs_maintainer", "remind_after") {
		c.Maintainer.RemindAfter.Duration = 24 * time.Hour
	}
	if c.Maintainer.SummaryTimeout.Duration == 0 {
		c.Maintainer.SummaryTimeout.Duration = 2 * time.Minute
	}
	if c.Maintainer.SummaryAPIURL == "" {
		c.Maintainer.SummaryAPIURL = "https://api.enmaas.devshift.net/v1"
	}
	if c.GitHub.APIURL == "" {
		c.GitHub.APIURL = "https://api.github.com"
	}
	c.GitHub.APIURL = strings.TrimRight(c.GitHub.APIURL, "/")
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

var (
	loginRe   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	slackUser = regexp.MustCompile(`^[UW][A-Z0-9]{6,}$`)
	channelID = regexp.MustCompile(`^[CGD][A-Z0-9]{6,}$`)
	channelNm = regexp.MustCompile(`^#[a-z0-9][a-z0-9_-]{0,79}$`)
	webhookRt = regexp.MustCompile(`^webhook:[a-z0-9][a-z0-9-]{0,40}$`)
	// "<workspace>:<channel>": a channel in another workspace, posted to
	// with that workspace's bot token (slack.WorkspaceRoute).
	workspaceRt = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,40}):(#[a-z0-9][a-z0-9_-]{0,79}|[CG][A-Z0-9]{6,})$`)
	groupID     = regexp.MustCompile(`^S[A-Z0-9]{6,}$`)
	groupName   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,79}$`)
)

func (c *Config) validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if c.GitHub.User == "" {
		add("github.user is required")
	} else if !loginRe.MatchString(c.GitHub.User) {
		add("github.user %q is not a GitHub login", c.GitHub.User)
	}
	if c.GitHub.PollInterval.Duration < 10*time.Second {
		add("github.poll_interval must be at least 10s")
	}
	if u := c.Health.HeartbeatURL; u != "" && !strings.HasPrefix(u, "https://") {
		add("health.heartbeat_url must be an https:// URL")
	}
	if c.Slack.DMUser != "" && !slackUser.MatchString(c.Slack.DMUser) {
		add("slack.dm_user %q is not a Slack member ID (like U0123456789)", c.Slack.DMUser)
	}
	if g := c.Maintainer.MentionGroup; g != "" && !groupID.MatchString(g) {
		add("needs_maintainer.mention_group %q is not a Slack user group ID (like S0123ABCD)", g)
	}
	if u := c.Maintainer.AuthorSlackID; u != "" && !slackUser.MatchString(u) {
		add("needs_maintainer.author_slack_id %q is not a Slack member ID (like U0123456789)", u)
	}
	if !groupName.MatchString(c.Maintainer.MentionName) {
		add("needs_maintainer.mention_name %q is not a Slack handle", c.Maintainer.MentionName)
	}
	if c.Maintainer.RemindAfter.Duration < 0 {
		add("needs_maintainer.remind_after must not be negative")
	}
	if c.Maintainer.SummaryTimeout.Duration < 0 {
		add("needs_maintainer.summary_timeout must not be negative")
	}
	if c.Maintainer.Summary && c.Maintainer.SummaryModel == "" {
		add("needs_maintainer.summary needs summary_model (the API's model ID)")
	}
	if u := c.Maintainer.SummaryAPIURL; !strings.HasPrefix(u, "https://") {
		add("needs_maintainer.summary_api_url %q must be an https:// URL", u)
	}
	checkEvents := func(where string, ts []event.Type) {
		for _, t := range ts {
			if !event.Valid(t) {
				add("%s: unknown event %q", where, t)
			}
		}
	}
	checkRoute := func(where string, rs []string) {
		for _, r := range rs {
			if r != "dm" && !channelNm.MatchString(r) && !channelID.MatchString(r) && !webhookRt.MatchString(r) && workspaceOf(r) == "" {
				add(`%s: route %q must be "dm", "#channel-name", a channel ID, "webhook:<name>" or "<workspace>:<channel>"`, where, r)
			}
		}
	}
	if q := c.Defaults.QuietHours; q != nil {
		if err := q.validate(); err != nil {
			add("defaults.quiet_hours: %v", err)
		}
	}
	checkEvents("defaults.events", c.Defaults.Events)
	checkRoute("defaults.route", c.Defaults.Route)
	for i, r := range c.Rules {
		where := c.RuleName(i)
		checkEvents(where+": match.events", r.Match.Events)
		if r.Match.Kind != "" && r.Match.Kind != event.Issue && r.Match.Kind != event.PR {
			add(`%s: match.kind must be "issue" or "pr"`, where)
		}
		if r.Then.Route != nil {
			checkRoute(where+": then.route", *r.Then.Route)
		}
		if r.Then.QuietHours != nil {
			if err := r.Then.QuietHours.validate(); err != nil {
				add("%s: then.quiet_hours: %v", where, err)
			}
		}
		if r.Then.Notify == nil && r.Then.Route == nil && r.Then.IgnoreAuthors == nil && r.Then.QuietHours == nil {
			add("%s: [rule.then] sets nothing", where)
		}
	}
	return errors.Join(errs...)
}

// ChannelRoutes lists every non-DM route the config can send to, sorted.
func (c *Config) ChannelRoutes() []string {
	set := map[string]bool{}
	add := func(rs []string) {
		for _, r := range rs {
			if r != "dm" {
				set[r] = true
			}
		}
	}
	add(c.Defaults.Route)
	for _, r := range c.Rules {
		if r.Then.Route != nil {
			add(*r.Then.Route)
		}
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// MayNotify reports whether any event of type t could be sent: it's in
// defaults.events, or some rule that can match it sets notify = true. The
// engine skips fetching sources whose events can never be sent.
func (c *Config) MayNotify(t event.Type) bool {
	for _, d := range c.Defaults.Events {
		if d == t {
			return true
		}
	}
	for _, r := range c.Rules {
		if r.Then.Notify == nil || !*r.Then.Notify {
			continue
		}
		if len(r.Match.Events) == 0 {
			return true
		}
		for _, m := range r.Match.Events {
			if m == t {
				return true
			}
		}
	}
	return false
}

// WebhookNames lists the names of every "webhook:<name>" route, sorted.
func (c *Config) WebhookNames() []string {
	var out []string
	for _, r := range c.ChannelRoutes() {
		if strings.HasPrefix(r, "webhook:") {
			out = append(out, strings.TrimPrefix(r, "webhook:"))
		}
	}
	return out
}

// workspaceOf returns the workspace in a "<workspace>:<channel>" route,
// "" for any other route.
func workspaceOf(route string) string {
	m := workspaceRt.FindStringSubmatch(route)
	if m == nil || m[1] == "webhook" {
		return ""
	}
	return m[1]
}

// WorkspaceNames lists the workspaces of every "<workspace>:<channel>"
// route, sorted and without repeats.
func (c *Config) WorkspaceNames() []string {
	var out []string
	for _, r := range c.ChannelRoutes() {
		if ws := workspaceOf(r); ws != "" && (len(out) == 0 || out[len(out)-1] != ws) {
			out = append(out, ws)
		}
	}
	return out
}

// UsesDM reports whether any default or rule routes to the DM.
func (c *Config) UsesDM() bool {
	has := func(rs []string) bool {
		for _, r := range rs {
			if r == "dm" {
				return true
			}
		}
		return false
	}
	if has(c.Defaults.Route) {
		return true
	}
	for _, r := range c.Rules {
		if r.Then.Route != nil && has(*r.Then.Route) {
			return true
		}
	}
	return false
}
