package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jflowers/gh-slack-notify/internal/engine"
	"github.com/jflowers/gh-slack-notify/internal/event"
)

func webhookServer(t *testing.T, reply string, status int, got *map[string]any) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("a webhook post must not carry the bot token")
		}
		b, _ := io.ReadAll(r.Body)
		if got != nil {
			_ = json.Unmarshal(b, got)
		}
		w.WriteHeader(status)
		io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	prev := webhookAllowed
	webhookAllowed = func(u string) bool { return strings.HasPrefix(u, srv.URL) }
	t.Cleanup(func() { webhookAllowed = prev })
	return srv.URL + "/services/T/B/x"
}

func TestSinkWebhookRoute(t *testing.T) {
	var got map[string]any
	url := webhookServer(t, "ok", 200, &got)
	s := &Sink{Client: New("xoxb-personal"), Webhooks: map[string]string{"fullsend": url}}
	e := event.Event{ID: "needs_maintainer:PR_1:1", Type: event.NeedsMaintainer, Kind: event.PR, Repo: "fullsend-ai/fullsend",
		Number: 7, Title: "T", URL: "https://github.com/x", Ping: "<!subteam^S0FULL|@fullsend-maintainers>", AuthorPing: "<@U0JAYFLOW>"}
	ch, ts, err := s.Deliver(context.Background(), e, "webhook:fullsend", engine.Thread{Channel: "C1", TS: "1.0"})
	if err != nil {
		t.Fatal(err)
	}
	if ch != "webhook:fullsend" || ts != "" {
		t.Errorf("webhook posts report no ts: %q %q", ch, ts)
	}
	if _, ok := got["thread_ts"]; ok {
		t.Error("webhooks can't thread")
	}
	text, _ := got["text"].(string)
	b := rawJSON(got["blocks"])
	for _, want := range []string{"<!subteam^S0FULL|@fullsend-maintainers>", "<@U0JAYFLOW>"} {
		if !strings.Contains(text, want) || !strings.Contains(string(b), want) {
			t.Errorf("text and blocks must both mention %s:\ntext %s\nblocks %s", want, text, b)
		}
	}
}

func TestWebhookErrors(t *testing.T) {
	url := webhookServer(t, "no_service", 404, nil)
	s := &Sink{Client: New(""), Webhooks: map[string]string{"gone": url}}
	_, err := s.Test(context.Background(), "webhook:gone", "hi")
	if !IsPermanent(err) || !strings.Contains(Describe(err), "deleted") {
		t.Errorf("no_service should be permanent with a hint: %v", err)
	}
	if strings.Contains(Describe(err), url) {
		t.Error("the webhook URL is secret and must not appear in errors")
	}
	if _, err := s.Test(context.Background(), "webhook:missing", "hi"); !IsPermanent(err) {
		t.Errorf("unconfigured webhook: %v", err)
	}
	if err := New("").PostWebhook(context.Background(), "https://evil.example/hook", Message{Text: "x"}); err == nil {
		t.Error("only hooks.slack.com URLs are allowed")
	}
}

func TestValidWebhookURL(t *testing.T) {
	if !ValidWebhookURL("https://hooks.slack.com/services/T/B/x") || ValidWebhookURL("http://hooks.slack.com/services/T/B/x") ||
		ValidWebhookURL("https://hooks.slack.com.evil.io/services/x") {
		t.Error("ValidWebhookURL")
	}
}

// rawJSON marshals v without escaping <, > and &, as Slack sees the text.
func rawJSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return buf.Bytes()
}
