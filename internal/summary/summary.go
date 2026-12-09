// Package summary asks an AI model for a short summary of a pull request,
// for the needs_maintainer nudge.
//
// It makes one call to an OpenAI-compatible chat completions API (by
// default EnMaaS). The PR's title, description and diff are fetched here and
// sent in the request; the model gets no tools and no other context. Only
// the API key, a secret of its own, goes with it: nothing else runs, so the
// daemon's sandbox needs only HTTPS out to one more host.
package summary

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

//go:embed prompt.md
var systemPrompt string

// DefaultAPIURL is EnMaaS's OpenAI-compatible API.
const DefaultAPIURL = "https://api.enmaas.devshift.net/v1"

// MaxLen caps a summary, in characters. The model is asked for 300.
const MaxLen = 400

// maxDiff caps how much of the diff goes into the request.
const maxDiff = 80 << 10

// maxTokens leaves room for a reasoning model to think before it answers.
const maxTokens = 16000

// GitHub is what a summary needs to read a PR.
type GitHub interface {
	PRDiff(ctx context.Context, repo string, n int) (string, error)
	PRText(ctx context.Context, repo string, n int) (title, body string, err error)
}

// Summarizer writes PR summaries.
type Summarizer struct {
	GitHub GitHub
	APIURL string // base URL, e.g. DefaultAPIURL; /chat/completions is added
	Key    string // bearer token
	HTTP   *http.Client
}

// Summarize returns a short plain-text summary of repo#n, or why there is
// none. model is the API's model ID. ctx bounds the whole thing.
func (s *Summarizer) Summarize(ctx context.Context, repo string, n int, model string) (string, error) {
	if s.Key == "" {
		return "", errors.New("no API key")
	}
	if model == "" {
		return "", errors.New("no model")
	}
	title, body, err := s.GitHub.PRText(ctx, repo, n)
	if err != nil {
		return "", fmt.Errorf("reading the PR: %w", err)
	}
	diff, err := s.GitHub.PRDiff(ctx, repo, n)
	if err != nil {
		return "", fmt.Errorf("reading the diff: %w", err)
	}
	text, err := s.complete(ctx, model, Prompt(fmt.Sprintf("%s#%d", repo, n), title, body, diff))
	if err != nil {
		return "", err
	}
	if text = Tidy(text); text == "" {
		return "", errors.New("the model gave no summary")
	}
	return text, nil
}

// complete sends one chat completion and returns the answer's text.
func (s *Summarizer) complete(ctx context.Context, model, prompt string) (string, error) {
	req, err := json.Marshal(map[string]any{
		"model":                 model,
		"max_completion_tokens": maxTokens,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": prompt},
		},
	})
	if err != nil {
		return "", err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.APIURL, "/")+"/chat/completions", bytes.NewReader(req))
	if err != nil {
		return "", err
	}
	hr.Header.Set("Authorization", "Bearer "+s.Key)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("User-Agent", "gh-slack-notify")
	hc := s.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 3 * time.Minute}
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var out struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	jerr := json.Unmarshal(b, &out)
	switch {
	case out.Error != nil && out.Error.Message != "":
		return "", fmt.Errorf("API %d: %s", resp.StatusCode, clip(out.Error.Message, 200))
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("API %d: %s", resp.StatusCode, clip(strings.TrimSpace(string(b)), 200))
	case jerr != nil:
		return "", fmt.Errorf("API answer doesn't parse: %w", jerr)
	case len(out.Choices) == 0:
		return "", errors.New("the API returned no answer")
	}
	c := out.Choices[0]
	if strings.TrimSpace(c.Message.Content) == "" && c.FinishReason == "length" {
		return "", errors.New("the model ran out of tokens before answering")
	}
	return c.Message.Content, nil
}

// Prompt is the user message for one PR.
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

var thinking = regexp.MustCompile(`(?s)<think>.*?</think>`)

// Tidy makes model text one plain line: no inline reasoning, no code
// fences, no leading "Summary:", whitespace collapsed, at most MaxLen
// characters.
func Tidy(s string) string {
	s = thinking.ReplaceAllString(s, "")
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
