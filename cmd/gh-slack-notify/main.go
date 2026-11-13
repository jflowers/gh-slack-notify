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
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/config"
	"github.com/jflowers/gh-slack-notify/internal/engine"
	"github.com/jflowers/gh-slack-notify/internal/github"
	"github.com/jflowers/gh-slack-notify/internal/render"
	"github.com/jflowers/gh-slack-notify/internal/state"
)

const usage = `gh-slack-notify — Slack notifications for GitHub activity

Usage:
  gh-slack-notify [global flags] <command> [flags]

Commands:
  once --dry-run [--backfill 24h] [--all]   run one poll cycle and print what would be sent
  explain <github-issue-or-pr-url>          show the events and rule decisions for one thread
  check                                     validate config and the GitHub token

Global flags:
  --config PATH             config file (default: $GH_SLACK_NOTIFY_CONFIG,
                            /etc/gh-slack-notify/config.toml, or
                            ~/.config/gh-slack-notify/config.toml)
  --state PATH              state database (default: $STATE_DIRECTORY/state.db or
                            ~/.local/state/gh-slack-notify/state.db)
  --github-token-file PATH  GitHub token file (default: $CREDENTIALS_DIRECTORY/github-token,
                            then $GITHUB_TOKEN, then 'gh auth token')
  -v                        debug logging
`

type globals struct {
	configPath string
	statePath  string
	tokenFile  string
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
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	cmd, rest := fs.Arg(0), fs.Args()[1:]
	switch cmd {
	case "once":
		return cmdOnce(ctx, g, rest, out)
	case "explain":
		return cmdExplain(ctx, g, rest, out)
	case "check":
		return cmdCheck(ctx, g, rest, out)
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
	if _, err := os.Stat("/etc/gh-slack-notify/config.toml"); err == nil {
		return "/etc/gh-slack-notify/config.toml"
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "gh-slack-notify", "config.toml")
}

// githubToken resolves the token and says where it came from.
func githubToken(g globals) (token, source string, err error) {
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
	if g.tokenFile != "" {
		t, err := read(g.tokenFile)
		return t, g.tokenFile, err
	}
	if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" {
		p := filepath.Join(d, "github-token")
		if _, err := os.Stat(p); err == nil {
			t, err := read(p)
			return t, "systemd credential github-token", err
		}
	}
	if t := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); t != "" {
		return t, "$GITHUB_TOKEN", nil
	}
	b, err := exec.Command("gh", "auth", "token").Output()
	if err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b)), "gh auth token (dev fallback)", nil
	}
	return "", "", errors.New("no GitHub token: pass --github-token-file, set GITHUB_TOKEN, or log in with gh")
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
	e := &engine.Engine{
		Config: cfg,
		GitHub: github.New(cfg.GitHub.APIURL, tok),
		Now:    time.Now,
		Log:    slog.Default(),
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
	if !*dry {
		return errors.New("Slack delivery isn't built yet (milestone M2); use 'once --dry-run'")
	}
	e, cleanup, err := newEngine(g, true)
	if err != nil {
		return err
	}
	defer cleanup()

	rep, err := e.Cycle(ctx, engine.Options{DryRun: true, Backfill: *backfill})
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
	fmt.Fprintf(out, "dry run: notifications %s · %d open PR(s) · %d to send · %d muted\n\n", feed, rep.PRs, sent, muted)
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
	return nil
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
	if cfg.UsesDM() && cfg.Slack.DMUser == "" {
		warn(`slack.dm_user is not set, but routes use "dm" (needed from M2)`)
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
	warn("not checked yet (delivery arrives in M2)")

	if problems > 0 {
		return fmt.Errorf("%d problem(s)", problems)
	}
	fmt.Fprintln(out, "\nAll checks passed.")
	return nil
}
