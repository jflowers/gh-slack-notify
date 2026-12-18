package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/engine"
	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/render"
)

// fakeSlack answers Web API calls and records what was posted.
type fakeSlack struct {
	opens   int
	posts   []map[string]any
	updates []map[string]any
	reply   map[string]string // method → raw JSON reply override
	code    int               // HTTP status override
}

func (f *fakeSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer xoxb-test" {
		io.WriteString(w, `{"ok":false,"error":"invalid_auth"}`)
		return
	}
	method := strings.TrimPrefix(r.URL.Path, "/")
	if f.code != 0 {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(f.code)
		return
	}
	if raw, ok := f.reply[method]; ok {
		io.WriteString(w, raw)
		return
	}
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	switch method {
	case "conversations.open":
		f.opens++
		io.WriteString(w, `{"ok":true,"channel":{"id":"D123"}}`)
	case "chat.postMessage":
		f.posts = append(f.posts, body)
		io.WriteString(w, `{"ok":true,"channel":"`+body["channel"].(string)+`","ts":"1700000000.000100"}`)
	case "chat.update":
		f.updates = append(f.updates, body)
		io.WriteString(w, `{"ok":true}`)
	case "auth.test":
		io.WriteString(w, `{"ok":true,"team":"T","user":"notifier","user_id":"U9"}`)
	default:
		io.WriteString(w, `{"ok":false,"error":"unknown_method"}`)
	}
}

func setup(t *testing.T) (*fakeSlack, *Sink) {
	f := &fakeSlack{reply: map[string]string{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := New("xoxb-test")
	c.BaseURL = srv.URL
	return f, &Sink{Client: c, DMUser: "U0JAY"}
}

var ev = event.Event{
	ID: "comment:1", Type: event.Comment, Repo: "o/r", Number: 7, Kind: event.PR,
	Title: "Fix <thing> & stuff", URL: "https://github.com/o/r/pull/7#issuecomment-1",
	Actor: "alice", Body: "<!channel> looks   good\n\nto me", At: time.Now(),
}

func TestDeliverDM(t *testing.T) {
	f, s := setup(t)
	for range 2 {
		ch, ts, err := s.Deliver(context.Background(), ev, "dm", engine.Thread{})
		if err != nil {
			t.Fatal(err)
		}
		if ch != "D123" || ts == "" {
			t.Fatalf("landed in %q %q", ch, ts)
		}
	}
	if f.opens != 1 {
		t.Errorf("DM channel should be opened once and cached, opened %d times", f.opens)
	}
	p := f.posts[0]
	if p["channel"] != "D123" || p["unfurl_links"] != false {
		t.Errorf("payload: %v", p)
	}
	if text := p["text"].(string); !strings.Contains(text, "@alice commented on o/r#7") {
		t.Errorf("fallback text: %q", text)
	}
	blocks := fmt.Sprint(p["blocks"])
	for _, want := range []string{
		`*alice* commented on <https://github.com/o/r/pull/7#issuecomment-1|o/r#7>`,
		`Fix &lt;thing&gt; &amp; stuff`,     // title escaped
		`&lt;!channel&gt; looks good to me`, // excerpt escaped and collapsed
		`Open on GitHub`,
	} {
		if !strings.Contains(blocks, want) {
			t.Errorf("blocks missing %s\n%s", want, blocks)
		}
	}
}

func TestDeliverChannelAndErrors(t *testing.T) {
	f, s := setup(t)
	if _, _, err := s.Deliver(context.Background(), ev, "#gh-team", engine.Thread{}); err != nil {
		t.Fatal(err)
	}
	if f.posts[0]["channel"] != "#gh-team" || f.opens != 0 {
		t.Errorf("channel route: %v", f.posts[0])
	}

	f.reply["chat.postMessage"] = `{"ok":false,"error":"not_in_channel"}`
	_, _, err := s.Deliver(context.Background(), ev, "#gh-team", engine.Thread{})
	if !IsPermanent(err) || IsAuth(err) || !strings.Contains(Describe(err), "invite the bot") {
		t.Errorf("not_in_channel: %v", err)
	}

	f.reply["chat.postMessage"] = `{"ok":false,"error":"invalid_auth"}`
	if _, _, err := s.Deliver(context.Background(), ev, "#gh-team", engine.Thread{}); !IsAuth(err) || IsPermanent(err) {
		t.Errorf("invalid_auth: %v", err)
	}

	f.code = http.StatusTooManyRequests
	_, _, err = s.Deliver(context.Background(), ev, "#gh-team", engine.Thread{})
	if RetryAfter(err) != 7*time.Second || IsPermanent(err) {
		t.Errorf("429: %v (retry after %v)", err, RetryAfter(err))
	}

	s.DMUser = ""
	f.code = 0
	if _, _, err := s.Deliver(context.Background(), ev, "dm", engine.Thread{}); !IsPermanent(err) {
		t.Errorf("dm with no dm_user should be permanent: %v", err)
	}
}

func TestAuthTest(t *testing.T) {
	_, s := setup(t)
	id, err := s.Client.AuthTest(context.Background())
	if err != nil || id.User != "notifier" {
		t.Fatalf("%+v %v", id, err)
	}
	s.Client.Token = "wrong"
	if _, err := s.Client.AuthTest(context.Background()); !IsAuth(err) {
		t.Fatalf("want auth error, got %v", err)
	}
}

func TestDeliverInThread(t *testing.T) {
	f, s := setup(t)
	if _, _, err := s.Deliver(context.Background(), ev, "#gh-team", engine.Thread{Channel: "C42", TS: "1.5"}); err != nil {
		t.Fatal(err)
	}
	p := f.posts[0]
	if p["channel"] != "C42" || p["thread_ts"] != "1.5" {
		t.Fatalf("a reply must go to the root's channel and thread: %v", p)
	}
	if _, _, err := s.Deliver(context.Background(), ev, "#gh-team", engine.Thread{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.posts[1]["thread_ts"]; ok {
		t.Fatalf("no thread means a top-level post: %v", f.posts[1])
	}
}

func TestDeliverDigest(t *testing.T) {
	f, s := setup(t)
	a := ev
	b := ev
	b.ID, b.Type, b.Actor, b.ReviewState, b.URL = "review:2", event.Approved, "dave", "APPROVED", "https://github.com/o/r/pull/7#pullrequestreview-2"
	c := event.Event{ID: "ready:x", Type: event.ReadyToMerge, Repo: "o/r", Number: 9, Kind: event.PR, Title: "Other <PR>", URL: "https://github.com/o/r/pull/9"}
	if _, _, err := s.DeliverDigest(context.Background(), "dm", []event.Event{a, b, c}); err != nil {
		t.Fatal(err)
	}
	p := f.posts[0]
	if p["text"] != "🌙 While you were away: 3 GitHub events on 2 items" {
		t.Errorf("fallback: %q", p["text"])
	}
	blocks := fmt.Sprint(p["blocks"])
	for _, want := range []string{
		"*<https://github.com/o/r/pull/7|o/r#7>* Fix &lt;thing&gt; &amp; stuff", // the item, not the comment anchor
		"💬 <https://github.com/o/r/pull/7#issuecomment-1|alice commented> · ✅ <https://github.com/o/r/pull/7#pullrequestreview-2|dave approved>",
		"*<https://github.com/o/r/pull/9|o/r#9>* Other &lt;PR&gt;",
		"🚀 <https://github.com/o/r/pull/9|is ready to merge>",
	} {
		if !strings.Contains(blocks, want) {
			t.Errorf("digest missing %q\n%s", want, blocks)
		}
	}
}

func TestDigestOverflow(t *testing.T) {
	var evs []event.Event
	for i := range 60 {
		e := ev
		e.ID, e.Number = fmt.Sprint("c", i), i
		evs = append(evs, e)
	}
	_, blocks := render.SlackDigest(evs)
	if len(blocks) > 50 {
		t.Fatalf("%d blocks; Slack allows 50", len(blocks))
	}
	last := fmt.Sprint(blocks[len(blocks)-1])
	if !strings.Contains(last, "…and 20 more events not shown") {
		t.Fatalf("overflow note: %s", last)
	}
}

func TestReviewRequestMessage(t *testing.T) {
	e := event.Event{ID: "review_requested:x:1", Type: event.ReviewRequested, Repo: "o/r", Number: 9, Kind: event.PR,
		Title: "Add X", URL: "https://github.com/o/r/pull/9", Actor: "carol", Team: "o/core"}
	text, blocks := render.Slack(e)
	if text != `👀 @carol requested your review on o/r#9 "Add X" (via @o/core)` {
		t.Errorf("fallback: %q", text)
	}
	if b := fmt.Sprint(blocks); !strings.Contains(b, "👀 *carol* requested your review on <https://github.com/o/r/pull/9|o/r#9> · Add X (via @o/core)") {
		t.Errorf("blocks: %s", b)
	}
	e.Actor, e.Team = "", ""
	if text, _ := render.Slack(e); text != `👀 Your review was requested on o/r#9 "Add X"` {
		t.Errorf("no requester: %q", text)
	}
}

func TestMergedMessage(t *testing.T) {
	e := event.Event{ID: "merged:x", Type: event.Merged, Repo: "o/r", Number: 9, Kind: event.PR,
		Title: "Add X", URL: "https://github.com/o/r/pull/9", Actor: "carol"}
	text, blocks := render.Slack(e)
	if text != `🟣 @carol merged o/r#9 "Add X"` {
		t.Errorf("fallback: %q", text)
	}
	if b := fmt.Sprint(blocks); !strings.Contains(b, "🟣 *carol* merged <https://github.com/o/r/pull/9|o/r#9> · Add X") {
		t.Errorf("blocks: %s", b)
	}
	_, blocks = render.SlackDigest([]event.Event{e})
	if b := fmt.Sprint(blocks); !strings.Contains(b, "🟣 <https://github.com/o/r/pull/9|carol merged>") {
		t.Errorf("digest: %s", b)
	}

	e.Actor = ""
	if text, _ := render.Slack(e); text != `🟣 o/r#9 "Add X" was merged` {
		t.Errorf("no merger: %q", text)
	}
	if _, blocks := render.SlackDigest([]event.Event{e}); !strings.Contains(fmt.Sprint(blocks), "🟣 <https://github.com/o/r/pull/9|merged>") {
		t.Errorf("digest, no merger: %s", fmt.Sprint(blocks))
	}
}

func TestMergedViaMessage(t *testing.T) {
	e := event.Event{ID: "merged:x", Type: event.Merged, Repo: "o/r", Number: 9, Kind: event.PR,
		Title: "Add X", URL: "https://github.com/o/r/pull/9", MergedVia: "auto-merge"}
	text, blocks := render.Slack(e)
	if text != `🟣 o/r#9 "Add X" was merged (auto-merge)` {
		t.Errorf("fallback: %q", text)
	}
	if b := fmt.Sprint(blocks); !strings.Contains(b, "🟣 <https://github.com/o/r/pull/9|o/r#9> was merged (auto-merge) · Add X") {
		t.Errorf("blocks: %s", b)
	}
	if _, blocks := render.SlackDigest([]event.Event{e}); !strings.Contains(fmt.Sprint(blocks), "🟣 <https://github.com/o/r/pull/9|merged (auto-merge)>") {
		t.Errorf("digest: %s", fmt.Sprint(blocks))
	}
	e.Actor, e.MergedVia = "alice", "merge queue"
	if text, _ := render.Slack(e); text != `🟣 @alice merged o/r#9 "Add X" (merge queue)` {
		t.Errorf("someone else's: %q", text)
	}
	if _, blocks := render.SlackDigest([]event.Event{e}); !strings.Contains(fmt.Sprint(blocks), "🟣 <https://github.com/o/r/pull/9|alice merged (merge queue)>") {
		t.Errorf("digest, someone else's: %s", fmt.Sprint(blocks))
	}
}

func TestWorkspaceRoute(t *testing.T) {
	home, s := setup(t)
	work := &fakeSlack{reply: map[string]string{}}
	srv := httptest.NewServer(work)
	t.Cleanup(srv.Close)
	wc := New("xoxb-test")
	wc.BaseURL = srv.URL
	s.Workspaces = map[string]*Client{"work": wc}

	ch, ts, err := s.Deliver(context.Background(), ev, "work:#forum-x", engine.Thread{})
	if err != nil {
		t.Fatal(err)
	}
	if len(home.posts) != 0 || len(work.posts) != 1 || work.posts[0]["channel"] != "#forum-x" || ch != "#forum-x" || ts == "" {
		t.Fatalf("a workspace route posts with that workspace's token to its channel: home %v, work %v", home.posts, work.posts)
	}
	// Threaded replies name the channel ID the first post landed in.
	if _, _, err := s.Deliver(context.Background(), ev, "work:#forum-x", engine.Thread{Channel: "C0WORK", TS: ts}); err != nil {
		t.Fatal(err)
	}
	if p := work.posts[1]; p["channel"] != "C0WORK" || p["thread_ts"] != ts {
		t.Fatalf("threaded reply: %v", p)
	}

	nudge := event.Event{ID: "needs_maintainer:PR_1:1", Type: event.NeedsMaintainer, Kind: event.PR, Repo: "o/r", Number: 7,
		Title: "T", URL: "https://github.com/o/r/pull/7", Ping: "<!subteam^S0FULLSEND|@fullsend-maintainers>", AuthorPing: "<@U0JAY1234>"}
	if err := s.Strike(context.Background(), nudge, "merged", "work:#forum-x", "C0WORK", ts); err != nil {
		t.Fatal(err)
	}
	if len(work.updates) != 1 || work.updates[0]["channel"] != "C0WORK" || work.updates[0]["ts"] != ts {
		t.Fatalf("strike should chat.update the message where it landed: %v", work.updates)
	}
	b, _ := json.Marshal(work.updates[0])
	if strings.Contains(string(b), "<!subteam") || strings.Contains(string(b), "<@U0JAY") || !strings.Contains(string(b), "Merged") {
		t.Fatalf("a struck nudge pings no one and says it merged: %s", b)
	}

	if err := s.Strike(context.Background(), nudge, "merged", "webhook:fullsend", "webhook:fullsend", ""); !IsPermanent(err) {
		t.Fatalf("webhook posts can't be edited, for good: %v", err)
	}
	if _, _, err := s.Deliver(context.Background(), ev, "play:#x", engine.Thread{}); !IsPermanent(err) {
		t.Fatalf("a workspace with no token fails for good: %v", err)
	}
}
