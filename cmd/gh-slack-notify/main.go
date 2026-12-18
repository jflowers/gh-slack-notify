// Command gh-slack-notify sends Slack messages for the GitHub events you care
// about. See SPEC.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/config"
	"github.com/jflowers/gh-slack-notify/internal/engine"
	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/github"
	"github.com/jflowers/gh-slack-notify/internal/health"
	"github.com/jflowers/gh-slack-notify/internal/render"
	"github.com/jflowers/gh-slack-notify/internal/slack"
	"github.com/jflowers/gh-slack-notify/internal/state"
	"github.com/jflowers/gh-slack-notify/internal/summary"
)

const usage = `gh-slack-notify — Slack notifications for GitHub activity

Usage:
  gh-slack-notify [global flags] <command> [flags]

Commands:
  run                                     poll and send until stopped (SIGHUP reloads the config)
  once [--dry-run] [--backfill 24h] [--all]
                                          run one poll cycle; --dry-run prints instead of sending
  explain <github-issue-or-pr-url>        show the events and rule decisions for one thread
  summarize <github-pr-url>               print the AI summary a nudge about the PR would carry
  nudge [--status] [--json] [--wait 60s] <pr>
                                          ask the running daemon to nudge the maintainers about a PR
                                          now; --status only says when it was last nudged
  check                                   validate config and both tokens, open the DM
  validate                                check the config file only (no network)
  version                                 print the build version
  test-slack [--nudge <pr>] [route]       send a test message to a route (default: dm); with
                                          --nudge, a nudge for that PR, summary included, no pings

Global flags:
  --config PATH             config file (default: $GH_SLACK_NOTIFY_CONFIG or
                            ~/.config/gh-slack-notify/config.toml)
  --state PATH              state database (default: $STATE_DIRECTORY/state.db or
                            ~/.local/state/gh-slack-notify/state.db)
  --github-token-file PATH  GitHub token file (default: $CREDENTIALS_DIRECTORY/github-token,
                            then $GITHUB_TOKEN, then the macOS Keychain, then 'gh auth token')
  --slack-token-file PATH   Slack bot token file (default: $CREDENTIALS_DIRECTORY/slack-token,
                            then $SLACK_BOT_TOKEN, then the macOS Keychain)

Keychain items use service "gh-slack-notify" and account "github-token" or
"slack-token". Store one without it touching your shell history:
  security add-generic-password -U -s gh-slack-notify -a slack-token -w
  -v                        debug logging
`

// version can be set with -ldflags "-X main.version=…"; otherwise it comes
// from the module version `go install …@v0.1.0` records.
var version = ""

func buildVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

type globals struct {
	configPath string
	statePath  string
	tokenFile  string
	slackFile  string
	verbose    bool
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "gh-slack-notify:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	var g globals
	fs := flag.NewFlagSet("gh-slack-notify", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	fs.StringVar(&g.configPath, "config", "", "")
	fs.StringVar(&g.statePath, "state", "", "")
	fs.StringVar(&g.tokenFile, "github-token-file", "", "")
	fs.StringVar(&g.slackFile, "slack-token-file", "", "")
	fs.BoolVar(&g.verbose, "v", false, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return errors.New("no command given")
	}
	level := slog.LevelInfo
	if g.verbose {
		level = slog.LevelDebug
	}
	opts := &slog.HandlerOptions{Level: level}
	if os.Getenv("INVOCATION_ID") != "" { // under systemd: structured logs for journald
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, opts)))
	} else {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, opts)))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd, rest := fs.Arg(0), fs.Args()[1:]
	switch cmd {
	case "run":
		return cmdRun(ctx, g, rest)
	case "test-slack":
		return cmdTestSlack(ctx, g, rest, out)
	case "once":
		return cmdOnce(ctx, g, rest, out)
	case "explain":
		return cmdExplain(ctx, g, rest, out)
	case "check":
		return cmdCheck(ctx, g, rest, out)
	case "summarize":
		return cmdSummarize(ctx, g, rest, out)
	case "nudge":
		return cmdNudge(ctx, g, rest, out)
	case "validate":
		cfg, err := config.Load(configPath(g))
		if err != nil {
			return fmt.Errorf("config %s: %w", configPath(g), err)
		}
		fmt.Fprintf(out, "%s: valid (user %s, %d rule(s))\n", configPath(g), cfg.GitHub.User, len(cfg.Rules))
		return nil
	case "version":
		fmt.Fprintln(out, buildVersion())
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(out, usage)
		return nil
	}
	fs.Usage()
	return fmt.Errorf("unknown command %q", cmd)
}

func configPath(g globals) string {
	if g.configPath != "" {
		return g.configPath
	}
	if p := os.Getenv("GH_SLACK_NOTIFY_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "gh-slack-notify", "config.toml")
}

// KeychainService is the macOS Keychain service the tokens are stored
// under, one item per token, with the account set to the token's name.
const KeychainService = "gh-slack-notify"

// keychainLookup reads a generic password from the login keychain. It is a
// variable so tests can stub it out.
var keychainLookup = func(account string) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", errors.New("keychain is macOS only")
	}
	b, err := exec.Command("security", "find-generic-password", "-s", KeychainService, "-a", account, "-w").Output()
	return strings.TrimSpace(string(b)), err
}

// resolveToken finds a secret, trying in order: the flag's file, the
// systemd credential, the environment variable, then the macOS Keychain.
// It says where the token came from ("" if nowhere).
func resolveToken(name, flagFile, envVar string) (token, source string, err error) {
	read := func(p string) (string, error) {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		t := strings.TrimSpace(string(b))
		if t == "" {
			return "", fmt.Errorf("%s is empty", p)
		}
		return t, nil
	}
	if flagFile != "" {
		t, err := read(flagFile)
		return t, flagFile, err
	}
	if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" {
		p := filepath.Join(d, name)
		if _, err := os.Stat(p); err == nil {
			t, err := read(p)
			return t, "systemd credential " + name, err
		}
	}
	if t := strings.TrimSpace(os.Getenv(envVar)); t != "" {
		return t, "$" + envVar, nil
	}
	if t, err := keychainLookup(name); err == nil && t != "" {
		return t, "macOS Keychain (" + KeychainService + "/" + name + ")", nil
	}
	return "", "", nil
}

const keychainHint = "security add-generic-password -U -s " + KeychainService + " -a %s -w"

// githubToken resolves the GitHub token and says where it came from.
func githubToken(g globals) (token, source string, err error) {
	t, src, err := resolveToken("github-token", g.tokenFile, "GITHUB_TOKEN")
	if err != nil || t != "" {
		return t, src, err
	}
	b, err := exec.Command("gh", "auth", "token").Output()
	if err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b)), "gh auth token (dev fallback)", nil
	}
	return "", "", fmt.Errorf("no GitHub token: store one with `"+keychainHint+"`, pass --github-token-file, set GITHUB_TOKEN, or log in with gh", "github-token")
}

// slackToken resolves the bot token and says where it came from.
func slackToken(g globals) (token, source string, err error) {
	t, src, err := resolveToken("slack-token", g.slackFile, "SLACK_BOT_TOKEN")
	if err != nil {
		return "", "", err
	}
	if t == "" {
		return "", "", fmt.Errorf("no Slack token: store one with `"+keychainHint+"`, pass --slack-token-file, or set SLACK_BOT_TOKEN", "slack-token")
	}
	if !strings.HasPrefix(t, "xoxb-") {
		return "", "", fmt.Errorf("Slack token from %s is not a bot token (want xoxb-…)", src)
	}
	return t, src, nil
}

// summaryKey resolves the summary API's key, "" if there is none: it's
// needed only with [needs_maintainer] summary on.
func summaryKey() (key, source string, err error) {
	return resolveToken("summary-api-key", "", "SUMMARY_API_KEY")
}

// webhookSecret is the credential name of a webhook route's URL.
func webhookSecret(name string) string { return "webhook-" + name }

// webhookEnv is the environment variable that can hold a webhook's URL.
func webhookEnv(name string) string {
	return "SLACK_WEBHOOK_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// webhookURL resolves one webhook route's URL and says where it came from.
func webhookURL(name string) (url, source string, err error) {
	u, src, err := resolveToken(webhookSecret(name), "", webhookEnv(name))
	if err != nil {
		return "", "", err
	}
	if u == "" {
		return "", "", fmt.Errorf("no URL for route webhook:%s: store it with `"+keychainHint+"`, or set $%s", name, webhookSecret(name), webhookEnv(name))
	}
	if !slack.ValidWebhookURL(u) {
		return "", "", fmt.Errorf("the secret for route webhook:%s (from %s) is not a https://hooks.slack.com/ URL", name, src)
	}
	return u, src, nil
}

// webhookURLs resolves every webhook route the config uses.
func webhookURLs(cfg *config.Config) (map[string]string, error) {
	out := map[string]string{}
	for _, name := range cfg.WebhookNames() {
		u, _, err := webhookURL(name)
		if err != nil {
			return nil, err
		}
		out[name] = u
	}
	return out, nil
}

// workspaceSecret is the credential name of a workspace route's bot token.
func workspaceSecret(name string) string { return "slack-token-" + name }

// workspaceEnv is the environment variable that can hold a workspace's bot token.
func workspaceEnv(name string) string {
	return "SLACK_BOT_TOKEN_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// workspaceToken resolves the bot token of one workspace route's
// workspace and says where it came from.
func workspaceToken(name string) (token, source string, err error) {
	t, src, err := resolveToken(workspaceSecret(name), "", workspaceEnv(name))
	if err != nil {
		return "", "", err
	}
	if t == "" {
		return "", "", fmt.Errorf("no bot token for workspace %s: store it with `"+keychainHint+"`, or set $%s", name, workspaceSecret(name), workspaceEnv(name))
	}
	if !strings.HasPrefix(t, "xoxb-") {
		return "", "", fmt.Errorf("the token for workspace %s (from %s) is not a bot token (want xoxb-…)", name, src)
	}
	return t, src, nil
}

// workspaceClients resolves a client for every workspace the routes use.
func workspaceClients(cfg *config.Config) (map[string]*slack.Client, error) {
	out := map[string]*slack.Client{}
	for _, name := range cfg.WorkspaceNames() {
		t, _, err := workspaceToken(name)
		if err != nil {
			return nil, err
		}
		out[name] = slack.New(t)
	}
	return out, nil
}

// newSink builds the Slack sink and teaches the engine Slack's error kinds.
func newSink(g globals, e *engine.Engine) (*slack.Sink, error) {
	if e.Config.UsesDM() && e.Config.Slack.DMUser == "" {
		return nil, errors.New(`routes use "dm" but slack.dm_user is not set (your Slack member ID: profile → ⋯ → Copy member ID)`)
	}
	tok, _, err := slackToken(g)
	if err != nil {
		return nil, err
	}
	hooks, err := webhookURLs(e.Config)
	if err != nil {
		return nil, err
	}
	wss, err := workspaceClients(e.Config)
	if err != nil {
		return nil, err
	}
	s := &slack.Sink{Client: slack.New(tok), DMUser: e.Config.Slack.DMUser, Webhooks: hooks, Workspaces: wss}
	e.Sink = s
	e.Errors = engine.DeliveryErrors{Permanent: slack.IsPermanent, RetryAfter: slack.RetryAfter}
	return s, nil
}

func newEngine(g globals, needState bool) (*engine.Engine, func(), error) {
	cfg, err := config.Load(configPath(g))
	if err != nil {
		return nil, nil, fmt.Errorf("config %s: %w", configPath(g), err)
	}
	tok, _, err := githubToken(g)
	if err != nil {
		return nil, nil, err
	}
	gh := github.New(cfg.GitHub.APIURL, tok)
	key, _, err := summaryKey()
	if err != nil {
		return nil, nil, err
	}
	e := &engine.Engine{
		Config:     cfg,
		GitHub:     gh,
		Now:        time.Now,
		Log:        slog.Default(),
		Summarizer: &summary.Summarizer{GitHub: gh, APIURL: cfg.Maintainer.SummaryAPIURL, Key: key},
	}
	cleanup := func() {}
	if needState {
		p := g.statePath
		if p == "" {
			p = state.DefaultPath()
		}
		db, err := state.Open(p)
		if err != nil {
			return nil, nil, fmt.Errorf("state %s: %w", p, err)
		}
		e.DB = db
		cleanup = func() { db.Close() }
	}
	return e, cleanup, nil
}

func cmdOnce(ctx context.Context, g globals, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("once", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "print instead of sending; write no state")
	backfill := fs.Duration("backfill", 0, "also consider activity this far back (e.g. 24h)")
	all := fs.Bool("all", false, "also print muted events")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e, cleanup, err := newEngine(g, true)
	if err != nil {
		return err
	}
	defer cleanup()
	if !*dry {
		if _, err := newSink(g, e); err != nil {
			return err
		}
	}

	rep, err := e.Cycle(ctx, engine.Options{DryRun: *dry, Backfill: *backfill})
	if err != nil {
		return err
	}
	feed := fmt.Sprintf("%d thread(s)", rep.Threads)
	if rep.NotModified {
		feed = "not modified"
	}
	sent, muted := 0, 0
	for _, o := range rep.Outcomes {
		if o.Decision.Notify {
			sent++
		} else {
			muted++
		}
	}
	if *dry {
		fmt.Fprintf(out, "dry run: notifications %s · %d open PR(s) · %d to send · %d muted\n\n", feed, rep.PRs, sent, muted)
	} else {
		fmt.Fprintf(out, "notifications %s · %d open PR(s) · %d new · %d muted · %d message(s) sent · %d queued\n\n",
			feed, rep.PRs, sent, muted, rep.Delivered, rep.Backlog)
	}
	for _, o := range rep.Outcomes {
		if o.Decision.Notify || *all {
			fmt.Fprintln(out, render.Outcome(o.Event, o.Decision))
		}
	}
	if muted > 0 && !*all {
		fmt.Fprintf(out, "(%d muted event(s) hidden; --all shows them)\n", muted)
	}
	for _, w := range rep.Warnings {
		fmt.Fprintln(out, "warning:", w)
	}
	if rep.SlackErr != nil {
		return fmt.Errorf("slack: %s (the rest stay queued for the next run)", slack.Describe(rep.SlackErr))
	}
	return nil
}

// nudgeRequestEvery is how often the daemon looks for nudges asked for by
// hand (the nudge command) while it waits between polls.
const nudgeRequestEvery = 3 * time.Second

func cmdRun(ctx context.Context, g globals, args []string) error {
	if len(args) != 0 {
		return errors.New("usage: run")
	}
	e, cleanup, err := newEngine(g, true)
	if err != nil {
		return err
	}
	defer cleanup()
	sink, err := newSink(g, e)
	if err != nil {
		return err
	}
	tok, _, _ := githubToken(g)
	path := configPath(g)
	log := slog.Default()

	if id, err := sink.Client.AuthTest(ctx); err != nil {
		log.Error("slack token check failed; events will queue until it works", "err", slack.Describe(err))
	} else {
		log.Info("slack ok", "team", id.Team, "bot", id.User)
	}

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	reload := make(chan struct{}, 1)
	go func() {
		for range hup {
			select {
			case reload <- struct{}{}:
			default:
			}
		}
	}()

	mon := &health.Monitor{
		HeartbeatURL: func() string { return e.Config.Health.HeartbeatURL },
		AlertsOn:     func() bool { return e.Config.AlertsOn() && sink.DMUser != "" },
		Notify: func(ctx context.Context, text string) error {
			_, err := sink.Test(ctx, "dm", text)
			return err
		},
		Describe: slack.Describe,
		HTTP:     &http.Client{Timeout: 10 * time.Second},
		Log:      log,
	}
	if e.Config.Health.HeartbeatURL == "" {
		log.Warn("health.heartbeat_url is not set; nothing will notice if this daemon stops")
	}

	log.Info("starting", "version", buildVersion(), "user", e.Config.GitHub.User, "config", path, "rules", len(e.Config.Rules),
		"poll_interval", e.Config.GitHub.PollInterval.Duration)
	err = e.Run(ctx, engine.RunHooks{
		Reload:       reload,
		Requests:     nudgeRequestEvery,
		After:        mon.Cycle,
		ReloadFailed: mon.ReloadFailed,
		Apply: func() error {
			cfg, err := config.Load(path)
			if err != nil {
				return err
			}
			if cfg.UsesDM() && cfg.Slack.DMUser == "" {
				return errors.New(`routes use "dm" but slack.dm_user is not set`)
			}
			if !strings.EqualFold(cfg.GitHub.User, e.Config.GitHub.User) {
				return fmt.Errorf("github.user changed (%s → %s); restart instead", e.Config.GitHub.User, cfg.GitHub.User)
			}
			sum := e.Summarizer.(*summary.Summarizer)
			if cfg.GitHub.APIURL != e.Config.GitHub.APIURL {
				gh := github.New(cfg.GitHub.APIURL, tok)
				e.GitHub = gh
				sum.GitHub = gh
			}
			sum.APIURL = cfg.Maintainer.SummaryAPIURL
			e.Config = cfg
			sink.DMUser = cfg.Slack.DMUser
			return nil
		},
	})
	log.Info("stopped")
	return err
}

func cmdTestSlack(ctx context.Context, g globals, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("test-slack", flag.ContinueOnError)
	nudge := fs.String("nudge", "", "send a needs_maintainer nudge for this PR (URL or owner/repo#N), with its summary but no pings")
	model := fs.String("model", "", "with --nudge: the summary model (default: needs_maintainer.summary_model)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	args = fs.Args()
	route := "dm"
	switch len(args) {
	case 0:
	case 1:
		route = args[0]
	default:
		return errors.New("usage: test-slack [--nudge <pr> [--model id]] [dm | #channel | channel-id | webhook:name | workspace:#channel]")
	}
	cfg, err := config.Load(configPath(g))
	if err != nil {
		return fmt.Errorf("config %s: %w", configPath(g), err)
	}
	s := &slack.Sink{Client: slack.New(""), DMUser: cfg.Slack.DMUser, Webhooks: map[string]string{}, Workspaces: map[string]*slack.Client{}}
	if name := slack.WebhookName(route); name != "" {
		u, _, err := webhookURL(name) // a webhook needs no bot token
		if err != nil {
			return err
		}
		s.Webhooks[name] = u
	} else if ws, _, ok := slack.WorkspaceRoute(route); ok {
		tok, _, err := workspaceToken(ws) // nor does another workspace's channel
		if err != nil {
			return err
		}
		s.Workspaces[ws] = slack.New(tok)
	} else {
		tok, _, err := slackToken(g)
		if err != nil {
			return err
		}
		s.Client = slack.New(tok)
	}
	if *nudge != "" {
		return testNudge(ctx, g, cfg, s, *nudge, *model, route, out)
	}
	p, err := s.Test(ctx, route, "👋 gh-slack-notify test message for route `"+route+"`")
	if err != nil {
		return errors.New(slack.Describe(err))
	}
	fmt.Fprintf(out, "sent to %s (channel %s, ts %s)\n", route, p.Channel, p.TS)
	return nil
}

// testNudge sends a needs_maintainer nudge for one PR to route, summary
// included, as the daemon would, but without its pings: the maintainers'
// group shows as plain text and I'm not mentioned. It records nothing.
func testNudge(ctx context.Context, g globals, cfg *config.Config, s *slack.Sink, ref, model, route string, out io.Writer) error {
	repo, n, err := parseThreadURL(ref)
	if err != nil {
		return err
	}
	tok, _, err := githubToken(g)
	if err != nil {
		return err
	}
	gh := github.New(cfg.GitHub.APIURL, tok)
	title, _, err := gh.PRText(ctx, repo, n)
	if err != nil {
		return err
	}
	ev := event.Event{
		ID: fmt.Sprintf("test-nudge:%s#%d:%d", repo, n, time.Now().Unix()), Type: event.NeedsMaintainer, Kind: event.PR,
		Repo: repo, Number: n, Title: title, URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, n),
		Ping: "@" + cfg.Maintainer.MentionName, At: time.Now(), Summarized: true,
	}
	if model == "" {
		model = cfg.Maintainer.SummaryModel
	}
	key, _, err := summaryKey()
	if err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, cfg.Maintainer.SummaryTimeout.Duration)
	defer cancel()
	sum := &summary.Summarizer{GitHub: gh, APIURL: cfg.Maintainer.SummaryAPIURL, Key: key}
	if ev.Summary, err = sum.Summarize(sctx, repo, n, model); err != nil {
		fmt.Fprintf(out, "no summary (%v); sending without one\n", err)
	}
	ch, ts, err := s.Deliver(ctx, ev, route, engine.Thread{})
	if err != nil {
		return errors.New(slack.Describe(err))
	}
	fmt.Fprintf(out, "sent a test nudge for %s#%d to %s (channel %s, ts %s)\n", repo, n, route, ch, ts)
	return nil
}

// redactURL shows a heartbeat URL's host but hides its secret path.
func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "(unparseable URL)"
	}
	return u.Scheme + "://" + u.Host + "/…"
}

var threadURL = regexp.MustCompile(`^/([^/]+)/([^/]+)/(?:issues|pull)/(\d+)`)

func parseThreadURL(s string) (repo string, n int, err error) {
	if m := regexp.MustCompile(`^([^/\s]+/[^/#\s]+)#(\d+)$`).FindStringSubmatch(s); m != nil {
		n, _ = strconv.Atoi(m[2])
		return m[1], n, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", 0, err
	}
	m := threadURL.FindStringSubmatch(u.Path)
	if m == nil {
		return "", 0, fmt.Errorf("%q is not an issue or PR URL (or owner/repo#N)", s)
	}
	n, _ = strconv.Atoi(m[3])
	return m[1] + "/" + m[2], n, nil
}

// cmdSummarize prints the summary a nudge about a PR would carry.
func cmdSummarize(ctx context.Context, g globals, args []string, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: summarize <github-pr-url | owner/repo#N>")
	}
	repo, n, err := parseThreadURL(args[0])
	if err != nil {
		return err
	}
	e, cleanup, err := newEngine(g, false)
	if err != nil {
		return err
	}
	defer cleanup()
	m := e.Config.Maintainer
	if !m.Summary {
		fmt.Fprintln(out, "(needs_maintainer.summary is off; nudges won't carry this)")
	}
	sctx, cancel := context.WithTimeout(ctx, m.SummaryTimeout.Duration)
	defer cancel()
	text, err := e.Summarizer.Summarize(sctx, repo, n, m.SummaryModel)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, text)
	return nil
}

func cmdExplain(ctx context.Context, g globals, args []string, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: explain <github-issue-or-pr-url | owner/repo#N>")
	}
	repo, n, err := parseThreadURL(args[0])
	if err != nil {
		return err
	}
	e, cleanup, err := newEngine(g, false)
	if err != nil {
		return err
	}
	defer cleanup()
	ex, err := e.Explain(ctx, repo, n)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s#%d: %d event(s) in its history\n\n", repo, n, len(ex.Outcomes))
	for _, o := range ex.Outcomes {
		fmt.Fprintln(out, render.Outcome(o.Event, o.Decision))
	}
	if ex.Ready != nil {
		fmt.Fprintf(out, "ready_to_merge: %s (%s)\n", ex.Ready.State, ex.Ready.Why)
		d := ex.Ready.Outcome.Decision
		if d.Notify {
			fmt.Fprintf(out, "    on becoming ready → send to %s\n", strings.Join(d.Route, ", "))
		} else {
			fmt.Fprintf(out, "    on becoming ready ✗ muted: %s\n", d.Reason)
		}
	}
	if ex.Awaiting != nil {
		fmt.Fprintf(out, "needs_maintainer: %s (%s)\n", ex.Awaiting.State, ex.Awaiting.Why)
		d := ex.Awaiting.Outcome.Decision
		if d.Notify {
			fmt.Fprintf(out, "    when waiting → nudge %s\n", strings.Join(d.Route, ", "))
		} else {
			fmt.Fprintf(out, "    when waiting ✗ muted: %s\n", d.Reason)
		}
	}
	return nil
}

func cmdCheck(ctx context.Context, g globals, args []string, out io.Writer) error {
	if len(args) != 0 {
		return errors.New("usage: check")
	}
	problems := 0
	ok := func(format string, a ...any) { fmt.Fprintf(out, "  ✓ "+format+"\n", a...) }
	warn := func(format string, a ...any) { fmt.Fprintf(out, "  ! "+format+"\n", a...) }
	fail := func(format string, a ...any) { problems++; fmt.Fprintf(out, "  ✗ "+format+"\n", a...) }

	path := configPath(g)
	fmt.Fprintf(out, "Config (%s)\n", path)
	cfg, err := config.Load(path)
	if err != nil {
		fail("%v", err)
		return fmt.Errorf("%d problem(s)", problems)
	}
	ok("valid: user %s, %d rule(s), defaults route to %s", cfg.GitHub.User, len(cfg.Rules), strings.Join(cfg.Defaults.Route, ", "))
	ok("quiet hours: %s; one thread per issue/PR: %v", cfg.Defaults.QuietHours, cfg.Slack.ThreadByItem)
	if cfg.UsesDM() && cfg.Slack.DMUser == "" {
		fail(`slack.dm_user is not set, but routes use "dm"`)
	}

	fmt.Fprintln(out, "GitHub")
	tok, src, err := githubToken(g)
	if err != nil {
		fail("%v", err)
		return fmt.Errorf("%d problem(s)", problems)
	}
	gh := github.New(cfg.GitHub.APIURL, tok)
	v, err := gh.Viewer(ctx)
	if err != nil {
		fail("token from %s: %v", src, err)
		return fmt.Errorf("%d problem(s)", problems)
	}
	if strings.EqualFold(v.Login, cfg.GitHub.User) {
		ok("token from %s authenticates as %s", src, v.Login)
	} else {
		fail("token from %s is for %s, but github.user is %s", src, v.Login, cfg.GitHub.User)
	}
	switch {
	case len(v.Scopes) == 0:
		warn("no classic scopes reported: fine-grained and app tokens can't read notifications; use a classic PAT")
	case !slices.Contains(v.Scopes, "repo"):
		fail("token scopes %v lack 'repo' (needed to read private repos)", v.Scopes)
	default:
		ok("scopes: %s", strings.Join(v.Scopes, ", "))
	}
	if _, err := gh.Notifications(ctx, time.Now().Add(-time.Hour), ""); err != nil {
		fail("notifications feed: %v", err)
	} else {
		ok("notifications feed readable")
	}
	if prs, err := gh.MyOpenPRs(ctx, cfg.GitHub.User, nil); err != nil {
		fail("open PR search: %v", err)
	} else {
		ok("%d open PR(s) authored by %s", len(prs), cfg.GitHub.User)
	}
	if orgs, err := gh.Orgs(ctx); err != nil {
		warn("could not list orgs: %v", err)
	} else {
		ok("orgs visible: %s", strings.Join(orgs.Logins, ", "))
		for _, id := range orgs.SSOBlockedID {
			name, err := gh.OrgLoginByID(ctx, id)
			if err != nil || name == "" {
				name = "org id " + id
			}
			fail("%s requires SAML SSO authorization for this token (github.com/settings/tokens → Configure SSO)", name)
		}
	}

	fmt.Fprintln(out, "Health")
	if cfg.Health.HeartbeatURL == "" {
		warn("health.heartbeat_url is not set: nothing will notice if the daemon stops")
	} else {
		ok("heartbeat goes to %s after each healthy cycle", redactURL(cfg.Health.HeartbeatURL))
	}
	if cfg.AlertsOn() && cfg.Slack.DMUser != "" {
		ok("problems a human must fix are DMed to %s (at most hourly per kind)", cfg.Slack.DMUser)
	} else {
		warn("error DMs are off (health.alerts = false, or no slack.dm_user)")
	}

	fmt.Fprintln(out, "State")
	p := g.statePath
	if p == "" {
		p = state.DefaultPath()
	}
	if db, err := state.Open(p); err != nil {
		fail("%s: %v", p, err)
	} else {
		db.Close()
		ok("%s", p)
	}

	fmt.Fprintln(out, "Slack")
	if stok, ssrc, err := slackToken(g); err != nil {
		fail("%v", err)
	} else {
		sc := slack.New(stok)
		if id, err := sc.AuthTest(ctx); err != nil {
			fail("token from %s: %s", ssrc, slack.Describe(err))
		} else {
			ok("token from %s is bot %s in %s", ssrc, id.User, id.Team)
			if cfg.Slack.DMUser != "" {
				if ch, err := sc.OpenDM(ctx, cfg.Slack.DMUser); err != nil {
					fail("open DM with %s: %s", cfg.Slack.DMUser, slack.Describe(err))
				} else {
					ok("DM with %s is open (%s)", cfg.Slack.DMUser, ch)
				}
			}
			var chans []string
			for _, r := range cfg.ChannelRoutes() {
				if _, _, ws := slack.WorkspaceRoute(r); !strings.HasPrefix(r, slack.WebhookPrefix) && !ws {
					chans = append(chans, r)
				}
			}
			if len(chans) > 0 {
				warn("channel routes %s aren't verified; try 'test-slack <route>' for each", strings.Join(chans, ", "))
			}
		}
	}

	for _, name := range cfg.WorkspaceNames() {
		tok, src, err := workspaceToken(name)
		if err != nil {
			fail("%v", err)
			continue
		}
		if id, err := slack.New(tok).AuthTest(ctx); err != nil {
			fail("workspace %s token from %s: %s", name, src, slack.Describe(err))
		} else {
			ok("workspace %s token from %s is bot %s in %s (try 'test-slack %s:<channel>' for each route)", name, src, id.User, id.Team, name)
		}
	}
	for _, name := range cfg.WebhookNames() {
		if _, src, err := webhookURL(name); err != nil {
			fail("%v", err)
		} else {
			ok("route webhook:%s has its URL from %s (not posted to; try 'test-slack webhook:%s')", name, src, name)
		}
	}
	if cfg.MayNotify(event.NeedsMaintainer) {
		m := cfg.Maintainer
		if m.MentionGroup == "" {
			warn("needs_maintainer.mention_group is not set: nudges name @%s but ping nobody", m.MentionName)
		} else {
			ok("nudges ping @%s (%s)", m.MentionName, m.MentionGroup)
		}
		if m.AuthorSlackID == "" {
			warn("needs_maintainer.author_slack_id is not set: nudges don't mention you")
		}
		if m.Summary {
			if _, src, err := summaryKey(); err != nil {
				fail("summary API key: %v", err)
			} else if src == "" {
				fail("needs_maintainer.summary is on but there's no API key (nudges go without a summary): store it with `"+keychainHint+"`, or set $SUMMARY_API_KEY", "summary-api-key")
			} else {
				ok("nudge summaries use %s at %s, key from %s (not called; try 'summarize <pr>')", m.SummaryModel, m.SummaryAPIURL, src)
			}
		}
	}

	if problems > 0 {
		return fmt.Errorf("%d problem(s)", problems)
	}
	fmt.Fprintln(out, "\nAll checks passed.")
	return nil
}
