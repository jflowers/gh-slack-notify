package engine

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/github"
)

// Quiet 22:00–07:00 UTC; mentions always come through.
const quietCfg = baseCfg + `
[defaults.quiet_hours]
start = "22:00"
end = "07:00"
tz = "UTC"

[[rule]]
name = "mentions are never quiet"
[rule.match]
events = ["mention"]
[rule.then]
quiet_hours = {}
`

// at sets the harness clock to hh:mm on t0's day (UTC).
func (h *harness) at(hh, mm int) {
	h.now = time.Date(t0.Year(), t0.Month(), t0.Day(), hh, mm, 0, 0, time.UTC)
}

func addComment(h *harness, n int, id int64, body string) {
	th := h.gh.Threads["o/r#"+strconv.Itoa(n)]
	th.Comments = append(th.Comments, comment(id, "bob", body, h.now))
	th.UpdatedAt = h.now
}

func TestQuietHoursDigest(t *testing.T) {
	h := newHarness(t, quietCfg)
	h.gh.Put("o/r", myPR(1))
	h.gh.Put("o/r", myPR(2))
	h.at(21, 0)
	h.cycle(Options{}) // initialize before quiet hours

	h.at(22, 30)
	addComment(h, 1, 5, "late comment")
	addComment(h, 2, 6, "@jflowers urgent")
	h.at(22, 31)
	rep := h.cycle(Options{})
	if got := h.sink.take(); !eq(got, "comment:6") {
		t.Fatalf("only the mention should go out during quiet hours, got %v", got)
	}
	if rep.Held != 1 || len(h.sink.digests) != 0 {
		t.Fatalf("the comment should be held: held=%d digests=%v", rep.Held, h.sink.digests)
	}
	var held bool
	for _, o := range rep.Outcomes {
		if o.Event.ID == "comment:5" {
			held = o.Decision.Notify && o.Decision.HeldUntil.Equal(time.Date(2026, 11, 14, 7, 0, 0, 0, time.UTC))
		}
	}
	if !held {
		t.Fatalf("outcome should say held until 07:00 tomorrow: %+v", rep.Outcomes)
	}

	h.advance(time.Hour) // 23:31: more activity, still quiet
	addComment(h, 1, 7, "another")
	h.advance(time.Minute)
	h.cycle(Options{})
	if len(h.sink.digests) != 0 {
		t.Fatal("digest sent before quiet hours ended")
	}

	h.now = time.Date(2026, 11, 14, 7, 1, 0, 0, time.UTC)
	rep = h.cycle(Options{})
	if len(h.sink.digests) != 1 || !slices.Equal(h.sink.digests[0], []string{"comment:5", "comment:7"}) {
		t.Fatalf("want one digest of both held comments, got %v", h.sink.digests)
	}
	if rep.Held != 0 || rep.Backlog != 0 || len(h.sink.take()) != 0 {
		t.Fatalf("after the digest nothing should be left or sent singly: %+v", rep)
	}
	h.advance(time.Minute)
	h.cycle(Options{})
	if len(h.sink.digests) != 1 {
		t.Fatalf("digest repeated: %v", h.sink.digests)
	}
}

func TestQuietHoursDrop(t *testing.T) {
	h := newHarness(t, baseCfg+`
[defaults.quiet_hours]
start = "22:00"
end = "07:00"
tz = "UTC"
mode = "drop"
`)
	h.gh.Put("o/r", myPR(1))
	h.at(21, 0)
	h.cycle(Options{})
	h.at(23, 0)
	addComment(h, 1, 5, "late")
	h.at(23, 1)
	rep := h.cycle(Options{})
	if len(rep.Outcomes) != 1 || rep.Outcomes[0].Decision.Notify || rep.Backlog != 0 {
		t.Fatalf("drop mode should record the event as muted: %+v", rep)
	}
	h.now = time.Date(2026, 11, 14, 8, 0, 0, 0, time.UTC)
	h.cycle(Options{})
	if len(h.sink.take()) != 0 || len(h.sink.digests) != 0 {
		t.Fatal("dropped event was sent later")
	}
}

func TestDigestRetriesWhenSlackIsDown(t *testing.T) {
	h := newHarness(t, quietCfg)
	h.gh.Put("o/r", myPR(1))
	h.at(21, 0)
	h.cycle(Options{})
	h.at(23, 0)
	addComment(h, 1, 5, "late")
	h.at(23, 1)
	h.cycle(Options{})

	h.sink.fail["dm"] = errors.New("down")
	h.now = time.Date(2026, 11, 14, 7, 1, 0, 0, time.UTC)
	rep := h.cycle(Options{})
	if rep.SlackErr == nil || rep.Held != 1 || len(h.sink.digests) != 0 {
		t.Fatalf("a failed digest must stay queued: %+v", rep)
	}
	delete(h.sink.fail, "dm")
	h.advance(MaxBackoff)
	h.cycle(Options{})
	if len(h.sink.digests) != 1 {
		t.Fatalf("digest not retried: %v", h.sink.digests)
	}
}

func TestThreadByItem(t *testing.T) {
	h := newHarness(t, baseCfg+`
[slack]
thread_by_item = true
`)
	h.gh.Put("o/r", myPR(1))
	h.gh.Put("o/r", myPR(2))
	h.cycle(Options{})

	h.advance(time.Minute)
	addComment(h, 1, 5, "first")
	h.advance(time.Minute)
	h.cycle(Options{})
	h.advance(time.Minute)
	addComment(h, 1, 6, "second")
	addComment(h, 2, 7, "other PR")
	h.advance(time.Minute)
	h.cycle(Options{})
	h.advance(time.Minute)
	h.gh.Threads["o/r#1"].Reviews = []github.Review{{ID: 9, State: "APPROVED", User: github.User{Login: "dave"}, SubmittedAt: h.now}}
	h.gh.Threads["o/r#1"].UpdatedAt = h.now
	h.advance(time.Minute)
	h.cycle(Options{})

	// comment:5 was the first message about o/r#1 (ts 1.0); later events on
	// that PR reply under it, and o/r#2 starts its own thread.
	if want := []string{"comment:6→1.0", "review:9→1.0"}; !slices.Equal(h.sink.threads, want) {
		t.Fatalf("threads = %v, want %v", h.sink.threads, want)
	}
}

func TestDigestsDoNotStartThreads(t *testing.T) {
	h := newHarness(t, quietCfg+`
[slack]
thread_by_item = true
`)
	h.gh.Put("o/r", myPR(1))
	h.at(21, 0)
	h.cycle(Options{})
	h.at(23, 0)
	addComment(h, 1, 5, "late")
	h.at(23, 1)
	h.cycle(Options{})
	h.now = time.Date(2026, 11, 14, 7, 1, 0, 0, time.UTC)
	h.cycle(Options{}) // digest

	h.advance(time.Minute)
	addComment(h, 1, 6, "morning")
	h.advance(time.Minute)
	h.cycle(Options{})
	if len(h.sink.threads) != 0 || !eq(h.sink.take(), "comment:6") {
		t.Fatalf("the first single message after a digest must be a new message: threads %v", h.sink.threads)
	}
}
