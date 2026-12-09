// Package summary asks an AI agent for a short summary of a pull request,
// for the needs_maintainer nudge.
//
// It runs opencode headless, the way gh-hud's supervisor does: in an empty
// directory under the state dir, with this program's own opencode config
// (opencode/agents/pr-summary.md, embedded), whose agent has no tools at
// all. The PR's title, description and diff are fetched here and passed in
// the prompt, so the agent needs neither GitHub access nor a checkout. Its
// model keys come from ~/.config/agent-env, loaded by the shell that starts
// it, so their values never pass through this program; the GitHub and Slack
// credentials are taken out of its environment.
package summary

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

//go:embed opencode/agents/pr-summary.md
var agentMD []byte

const agentName = "pr-summary"

// MaxLen caps a summary, in characters. The agent is asked for 300.
const MaxLen = 400

// maxDiff caps how much of the diff goes into the prompt. The prompt is one
// argument to opencode, and Linux allows 128 KiB per argument.
const maxDiff = 80 << 10

// GitHub is what a summary needs to read a PR.
type GitHub interface {
	PRDiff(ctx context.Context, repo string, n int) (string, error)
	PRText(ctx context.Context, repo string, n int) (title, body string, err error)
}

// Spec is one opencode run.
type Spec struct {
	Dir       string // working directory (empty)
	ConfigDir string // OPENCODE_CONFIG_DIR, holding agents/pr-summary.md
	Model     string // provider/model, or "" for opencode's default
	Title     string
	Prompt    string
}

// Summarizer writes PR summaries.
type Summarizer struct {
	GitHub GitHub
	// Dir holds the opencode config and the run's working directory,
	// e.g. a "summary" directory beside the state database.
	Dir string
	// Run runs opencode; nil runs the real one (tests stub it).
	Run func(ctx context.Context, s Spec) ([]byte, error)
}

// Summarize returns a short plain-text summary of repo#n, or why there is
// none. model is opencode's provider/model, "" for its default.
func (s *Summarizer) Summarize(ctx context.Context, repo string, n int, model string) (string, error) {
	title, body, err := s.GitHub.PRText(ctx, repo, n)
	if err != nil {
		return "", fmt.Errorf("reading the PR: %w", err)
	}
	diff, err := s.GitHub.PRDiff(ctx, repo, n)
	if err != nil {
		return "", fmt.Errorf("reading the diff: %w", err)
	}
	cfgDir := filepath.Join(s.Dir, "opencode")
	work := filepath.Join(s.Dir, "work")
	for _, d := range []string{filepath.Join(cfgDir, "agents"), work} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", err
		}
	}
	agentFile := filepath.Join(cfgDir, "agents", agentName+".md")
	if old, err := os.ReadFile(agentFile); err != nil || !bytes.Equal(old, agentMD) {
		if err := os.WriteFile(agentFile, agentMD, 0o600); err != nil {
			return "", fmt.Errorf("writing the agent: %w", err)
		}
	}
	run := s.Run
	if run == nil {
		run = RunOpencode
	}
	ref := fmt.Sprintf("%s#%d", repo, n)
	out, runErr := run(ctx, Spec{Dir: work, ConfigDir: cfgDir, Model: model,
		Title: "gh-slack-notify summary: " + ref, Prompt: Prompt(ref, title, body, diff)})
	text, err := answer(out)
	if err != nil {
		if runErr != nil {
			return "", fmt.Errorf("%w (opencode: %w)", err, runErr)
		}
		return "", err
	}
	return text, nil
}

// Prompt is the brief for one PR.
func Prompt(ref, title, body, diff string) string {
	if body = strings.TrimSpace(body); body == "" {
		body = "(none)"
	}
	note := ""
	if len(diff) > maxDiff {
		cut := strings.LastIndexByte(diff[:maxDiff], '\n')
		if cut < 0 {
			cut = maxDiff
		}
		diff = diff[:cut]
		note = "\n(The diff is cut off here; it continues.)"
	}
	if len(body) > 16<<10 {
		body = body[:16<<10] + "…"
	}
	return fmt.Sprintf("Summarize pull request %s.\n\n## Title\n%s\n\n## Description\n%s\n\n## Diff\n```diff\n%s\n```%s\n",
		ref, title, body, diff, note)
}

// shell starts opencode with the model keys from agent-env. The prompt is
// $1. agent-env holds plain KEY=value lines, so set -a exports them.
const shell = `if [ -r "$HOME/.config/agent-env" ]; then set -a; . "$HOME/.config/agent-env"; set +a; fi
set -- "$1" --agent ` + agentName + ` --format json --title "$SUMMARY_TITLE"
if [ -n "$SUMMARY_MODEL" ]; then set -- "$@" --model "$SUMMARY_MODEL"; fi
prompt=$1
shift
exec "$SUMMARY_OPENCODE" run "$@" "$prompt"
`

// RunOpencode runs opencode headless. Stdin is the null device: opencode
// run waits on an open stdin.
func RunOpencode(ctx context.Context, s Spec) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", shell, "sh", s.Prompt) //nolint:gosec // fixed script; the prompt is an argument
	cmd.Dir = s.Dir
	cmd.Env = append(scrubbedEnv(os.Environ()),
		"OPENCODE_CONFIG_DIR="+s.ConfigDir,
		"OPENCODE_DISABLE_PROJECT_CONFIG=1",
		"SUMMARY_OPENCODE="+Binary(),
		"SUMMARY_MODEL="+s.Model,
		"SUMMARY_TITLE="+s.Title,
	)
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if ctx.Err() != nil {
		err = fmt.Errorf("timed out: %w", ctx.Err())
	}
	return out.Bytes(), err
}

// scrubbedEnv drops this program's own credentials: the agent reads only
// what the prompt gives it.
func scrubbedEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "GITHUB_TOKEN", k == "GH_TOKEN", k == "CREDENTIALS_DIRECTORY",
			k == "SLACK_BOT_TOKEN", strings.HasPrefix(k, "SLACK_WEBHOOK_"):
			continue
		}
		out = append(out, kv)
	}
	return out
}

// Binary finds opencode: on PATH, else where mise, Homebrew or an install
// script put it (a systemd user service has a short PATH).
func Binary() string {
	if p, err := exec.LookPath("opencode"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		filepath.Join(home, ".local", "share", "mise", "shims", "opencode"),
		filepath.Join(home, ".local", "bin", "opencode"),
		filepath.Join(home, ".opencode", "bin", "opencode"),
		"/opt/homebrew/bin/opencode",
		"/usr/local/bin/opencode",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "opencode"
}

// answer is the agent's summary in an `opencode run --format json`
// stream: its text, tidied and cut to MaxLen, or why there is none.
func answer(out []byte) (string, error) {
	var text strings.Builder
	var runErr string
	for _, line := range bytes.Split(out, []byte("\n")) {
		var ev struct {
			Type string `json:"type"`
			Part struct {
				Text string `json:"text"`
			} `json:"part"`
			Error struct {
				Data struct {
					Message string `json:"message"`
				} `json:"data"`
			} `json:"error"`
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "text":
			text.WriteString(ev.Part.Text)
			text.WriteString("\n")
		case "error":
			runErr = ev.Error.Data.Message
		}
	}
	s := Tidy(text.String())
	if s == "" {
		if runErr != "" {
			return "", fmt.Errorf("the run failed: %s", clip(runErr, 160))
		}
		return "", errors.New("the agent gave no summary")
	}
	return s, nil
}

// Tidy makes agent text one plain line: no code fences, no leading
// "Summary:", whitespace collapsed, at most MaxLen characters.
func Tidy(s string) string {
	s = strings.ReplaceAll(s, "```", "")
	s = strings.Join(strings.Fields(s), " ")
	for _, p := range []string{"Summary:", "**Summary:**", "TL;DR:"} {
		if len(s) >= len(p) && strings.EqualFold(s[:len(p)], p) {
			s = strings.TrimSpace(s[len(p):])
		}
	}
	return clip(s, MaxLen)
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n-1])) + "…"
}
