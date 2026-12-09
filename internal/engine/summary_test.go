package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/github"
)

// summarizer is a stub Summarizer that counts its calls.
type summarizer struct {
	text  string
	err   error
	calls int
	model string
}

func (s *summarizer) Summarize(_ context.Context, repo string, n int, model string) (string, error) {
	s.calls++
	s.model = model
	return s.text, s.err
}

// summaryConfig is nudgeCfg with summaries on.
func summaryConfig() string {
	return strings.Replace(nudgeCfg, `remind_after = "24h"`,
		`remind_after = "24h"
summary = true
summary_model = "opencode/some-model"`, 1)
}

func nudged(h *harness) []event.Event {
	var out []event.Event
	for _, e := range h.sink.got {
		if e.Type == event.NeedsMaintainer {
			out = append(out, e)
		}
	}
	return out
}

func TestNudgeSummary(t *testing.T) {
	h := newHarness(t, summaryConfig())
	s := &summarizer{text: "Adds the thing, so the other thing works."}
	h.e.Summarizer = s
	h.cycle(Options{}) // first run
	h.gh.PRs = []github.PR{waiting("PR_1", 2)}
	h.advance(time.Minute)
	h.cycle(Options{})
	got := nudged(h)
	if len(got) != 1 || got[0].Summary != s.text || !got[0].Summarized {
		t.Fatalf("want one nudge with the summary, got %+v", got)
	}
	if s.calls != 1 || s.model != "opencode/some-model" {
		t.Fatalf("calls = %d, model = %q", s.calls, s.model)
	}
}

func TestNudgeSummaryFailureStillSends(t *testing.T) {
	h := newHarness(t, summaryConfig())
	h.e.Summarizer = &summarizer{err: errors.New("model down")}
	h.cycle(Options{})
	h.gh.PRs = []github.PR{waiting("PR_1", 2)}
	h.advance(time.Minute)
	rep := h.cycle(Options{})
	got := nudged(h)
	if len(got) != 1 || got[0].Summary != "" {
		t.Fatalf("want the nudge without a summary, got %+v", got)
	}
	if len(rep.Warnings) == 0 {
		t.Fatal("a failed summary should warn")
	}
}

// A nudge that fails to send keeps its summary for the retry, without
// asking the agent again.
func TestNudgeSummaryKeptForRetry(t *testing.T) {
	h := newHarness(t, summaryConfig())
	s := &summarizer{text: "First words."}
	h.e.Summarizer = s
	h.cycle(Options{})
	h.gh.PRs = []github.PR{waiting("PR_1", 2)}
	h.sink.fail["webhook:fullsend"] = errors.New("slack down")
	h.advance(time.Minute)
	h.cycle(Options{})
	if len(nudged(h)) != 0 {
		t.Fatal("the send should have failed")
	}
	delete(h.sink.fail, "webhook:fullsend")
	s.text = "Different words."
	h.advance(time.Hour)
	if err := h.e.Flush(context.Background(), &Report{}); err != nil {
		t.Fatal(err)
	}
	got := nudged(h)
	if len(got) != 1 || got[0].Summary != "First words." || s.calls != 1 {
		t.Fatalf("retry: got %+v after %d call(s)", got, s.calls)
	}
}

func TestNudgeSummaryOff(t *testing.T) {
	h := newHarness(t, nudgeCfg)
	s := &summarizer{text: "x"}
	h.e.Summarizer = s
	h.cycle(Options{})
	h.gh.PRs = []github.PR{waiting("PR_1", 2)}
	h.advance(time.Minute)
	h.cycle(Options{})
	if got := nudged(h); len(got) != 1 || got[0].Summary != "" || s.calls != 0 {
		t.Fatalf("summary off: got %+v, %d call(s)", got, s.calls)
	}
}
