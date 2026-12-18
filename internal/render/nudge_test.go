package render

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jflowers/gh-slack-notify/internal/event"
)

func nudgeEvent(id, ping string) event.Event {
	return event.Event{ID: id, Type: event.NeedsMaintainer, Kind: event.PR, Repo: "fullsend-ai/fullsend",
		Number: 7, Title: "Teach the <bot> manners", URL: "https://github.com/fullsend-ai/fullsend/pull/7", Ping: ping}
}

func TestNudgeSlack(t *testing.T) {
	const ping = "<!subteam^S0FULLSEND|@fullsend-maintainers>"
	text, blocks := Slack(nudgeEvent("needs_maintainer:PR_1:1", ping))
	if !strings.Contains(text, ping) {
		t.Errorf("fallback text must carry the real mention so the group is pinged: %q", text)
	}
	b := rawJSON(blocks)
	body := string(b)
	for _, want := range []string{"<!subteam^S0FULLSEND|@fullsend-maintainers>", "<https://github.com/fullsend-ai/fullsend/pull/7|fullsend-ai/fullsend#7>", "Teach the &lt;bot&gt; manners"} {
		if !strings.Contains(body, want) {
			t.Errorf("blocks missing %q:\n%s", want, body)
		}
	}
}

func TestNudgeVariety(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		seen[nudgeLine(nudgeEvent(fmt.Sprintf("needs_maintainer:PR_%d:1", i), ""), "@m", "L")] = true
	}
	if len(seen) < len(nudges)/2 {
		t.Errorf("only %d distinct nudges across 200 events", len(seen))
	}
	e := nudgeEvent("needs_maintainer:PR_1:1", "")
	if nudgeLine(e, "@m", "L") != nudgeLine(e, "@m", "L") {
		t.Error("the same event must always say the same thing (retries)")
	}
	for _, n := range nudges {
		if got := fmt.Sprintf(n, "PING", "LINK"); !strings.Contains(got, "PING") || !strings.Contains(got, "LINK") || strings.Contains(got, "%!") {
			t.Errorf("template must use the ping and the link: %q", got)
		}
	}
}

func TestSlackPingRejectsOtherMarkup(t *testing.T) {
	for _, bad := range []string{"<!channel>", "<!subteam^S1|x><!here>", "@team <!here>"} {
		if got := slackPing(bad); strings.Contains(got, "<!") {
			t.Errorf("slackPing(%q) = %q passes markup through", bad, got)
		}
	}
	if got := slackPing("@maintainers"); got != "@maintainers" {
		t.Errorf("plain label: %q", got)
	}
}

func TestNudgeHeadline(t *testing.T) {
	got := Headline(nudgeEvent("x", "<!subteam^S0FULLSEND|@fullsend-maintainers>"))
	want := `🙏 @fullsend-maintainers: fullsend-ai/fullsend#7 "Teach the <bot> manners" needs a maintainer's approval`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestNudgeAuthor(t *testing.T) {
	e := nudgeEvent("x", "<!subteam^S0FULLSEND|@fullsend-maintainers>")
	if authorLine(e) != "" {
		t.Error("no author configured: no credit line")
	}
	e.AuthorPing = "<@U0JAYFLOW>"
	text, blocks := Slack(e)
	b := rawJSON(blocks)
	if !strings.Contains(text, "<@U0JAYFLOW>") || !strings.Contains(string(b), "<@U0JAYFLOW>") {
		t.Errorf("author must be mentioned in text and blocks: %s / %s", text, b)
	}
	e.AuthorPing = "<!channel>"
	if authorLine(e) != "" {
		t.Error("only a user mention is allowed as the author ping")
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

func TestNudgeSummary(t *testing.T) {
	e := nudgeEvent("needs_maintainer:PR_1:1", "")
	e.Summary = "Adds <!channel> support & fixes a bug."
	_, blocks := Slack(e)
	body := string(rawJSON(blocks))
	if !strings.Contains(body, ">📝 Adds &lt;!channel&gt; support &amp; fixes a bug.") {
		t.Errorf("want the summary quoted and escaped:\n%s", body)
	}
	_, blocks = Slack(nudgeEvent("needs_maintainer:PR_1:1", ""))
	if strings.Contains(string(rawJSON(blocks)), "📝") {
		t.Error("no summary, no summary line")
	}
}

func TestNudgeStruck(t *testing.T) {
	e := nudgeEvent("needs_maintainer:PR_1:1", "<!subteam^S0FULLSEND|@fullsend-maintainers>")
	e.Title = "Use ~ for home"
	e.AuthorPing = "<@U0JAYFLOW>"
	text, blocks := SlackStruck(e, "merged")
	body := string(rawJSON(blocks))
	for _, bad := range []string{"<!subteam", "<@U0JAY", "Use ~"} {
		if strings.Contains(body+text, bad) {
			t.Errorf("struck nudge has %q:\n%s", bad, body)
		}
	}
	for _, want := range []string{"~" + nudgeLine(e, "@fullsend-maintainers", "<https://github.com/fullsend-ai/fullsend/pull/7|fullsend-ai/fullsend#7>") + "~", "Merged"} {
		if !strings.Contains(body, strings.ReplaceAll(want, "\"", "\\\"")) {
			t.Errorf("struck nudge missing %q:\n%s", want, body)
		}
	}
	if _, blocks := SlackStruck(e, "closed"); !strings.Contains(string(rawJSON(blocks)), "Closed") {
		t.Error("a closed PR's nudge should say so")
	}
}
