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

	"github.com/jflowers/gh-slack-notify/internal/event"
)

// fakeSlack answers Web API calls and records what was posted.
type fakeSlack struct {
	opens int
	posts []map[string]any
	reply map[string]string // method → raw JSON reply override
	code  int               // HTTP status override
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
		ch, ts, err := s.Deliver(context.Background(), ev, "dm")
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
	if _, _, err := s.Deliver(context.Background(), ev, "#gh-team"); err != nil {
		t.Fatal(err)
	}
	if f.posts[0]["channel"] != "#gh-team" || f.opens != 0 {
		t.Errorf("channel route: %v", f.posts[0])
	}

	f.reply["chat.postMessage"] = `{"ok":false,"error":"not_in_channel"}`
	_, _, err := s.Deliver(context.Background(), ev, "#gh-team")
	if !IsPermanent(err) || IsAuth(err) || !strings.Contains(Describe(err), "invite the bot") {
		t.Errorf("not_in_channel: %v", err)
	}

	f.reply["chat.postMessage"] = `{"ok":false,"error":"invalid_auth"}`
	if _, _, err := s.Deliver(context.Background(), ev, "#gh-team"); !IsAuth(err) || IsPermanent(err) {
		t.Errorf("invalid_auth: %v", err)
	}

	f.code = http.StatusTooManyRequests
	_, _, err = s.Deliver(context.Background(), ev, "#gh-team")
	if RetryAfter(err) != 7*time.Second || IsPermanent(err) {
		t.Errorf("429: %v (retry after %v)", err, RetryAfter(err))
	}

	s.DMUser = ""
	f.code = 0
	if _, _, err := s.Deliver(context.Background(), ev, "dm"); !IsPermanent(err) {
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
