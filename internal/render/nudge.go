package render

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"

	"github.com/jflowers/gh-slack-notify/internal/event"
)

// nudges are the needs_maintainer messages. Each takes the ping (%[1]s) and
// the PR link (%[2]s); the title follows on its own. One is picked per event,
// so a reminder usually reads differently from the first ask.
var nudges = []string{
	"🥺👉👈 Hey %[1]s, %[2]s is all dressed up with nowhere to merge. One teeny approval, pretty please? 🙏",
	"🟢✅🟢 Checks are green, conflicts are zero, and %[2]s is staring longingly at the merge button. %[1]s, would you do the honors? 💚",
	"🚨 Paging %[1]s! 🚨 %[2]s has been spotted loitering by the merge button. Please approve it before it starts a podcast. 🎙️",
	"☕ %[1]s, grab a coffee and give %[2]s a quick once-over? It's only missing your blessing. 😇",
	"🐢💨 %[2]s did everything right: tests pass, no conflicts, homework done. Now it just needs a gold star ⭐ from %[1]s!",
	"🍕 Will trade pizza for approvals. %[1]s, %[2]s is ready and waiting. 🍕🍕",
	"📮 Knock knock, %[1]s! Who's there? A PR. A PR who? %[2]s, who'd *love* to be merged today. 🚪✨",
	"🦖 RAWR means \"please review\" in dinosaur. %[1]s, %[2]s is green and only needs your approval! 🦕",
	"🎯 %[2]s: ✅ CI ✅ mergeable ✅ vibes ❌ maintainer approval. %[1]s, care to complete the set? 🏆",
	"🌱 %[2]s has been watered, given sunlight and told it's a good PR. %[1]s, one approval and it blossoms! 🌸",
	"🎤 *taps mic* Is this thing on? %[1]s, %[2]s is ready for its big moment. All it needs is your approval. 🎶",
	"🐈 %[2]s is sitting politely by the door waiting to be let out. %[1]s, could you approve it? 🐾",
}

// nudgeLine picks e's nudge, stably by event ID so a retry says the same thing.
func nudgeLine(e event.Event, ping, link string) string {
	h := fnv.New32a()
	h.Write([]byte(e.ID))
	return fmt.Sprintf(nudges[h.Sum32()%uint32(len(nudges))], ping, link)
}

// pingLabel is the readable form of a ping: "@fullsend-maintainers" for
// "<!subteam^S…|@fullsend-maintainers>".
func pingLabel(ping string) string {
	if strings.HasPrefix(ping, "<!subteam^") {
		if _, label, ok := strings.Cut(strings.TrimSuffix(ping, ">"), "|"); ok {
			return label
		}
		return "@maintainers"
	}
	if ping == "" {
		return "@maintainers"
	}
	return ping
}

// slackPing is the ping as Slack markup. A ping that isn't a user group
// mention from config is escaped, so it can't smuggle in other markup.
func slackPing(ping string) string {
	if strings.HasPrefix(ping, "<!subteam^") && strings.HasSuffix(ping, ">") && !strings.ContainsAny(ping[1:len(ping)-1], "<>") {
		return ping
	}
	return esc(pingLabel(ping))
}

var userPing = regexp.MustCompile(`^<@[UW][A-Z0-9]+>$`)

// authorLine credits the PR to its author with a real mention, so they're
// notified and follow any thread the maintainers start. "" without one.
func authorLine(e event.Event) string {
	if !userPing.MatchString(e.AuthorPing) {
		return ""
	}
	return " · 🙋 from " + e.AuthorPing
}

// SlackStruck is a nudge once its PR is settled, to replace the original
// with chat.update: the ask struck through, then the outcome. It pings no
// one (the group and the author appear as plain text), so the edit can't
// notify anyone again.
//
//	~🥺👉👈 Hey @fullsend-maintainers, o/r#12 is all dressed up…~
//	~_Add a thing_~
//	✅ Merged, thanks!
func SlackStruck(e event.Event, outcome string) (text string, blocks []any) {
	link := fmt.Sprintf("<%s|%s>", escURL(e.URL), esc(e.Ref()))
	ask := nudgeLine(e, esc(pingLabel(e.Ping)), link)
	var lines []string
	// A ~ in the title would end the strike early.
	for _, l := range []string{ask, "_" + strings.ReplaceAll(esc(e.Title), "~", "∼") + "_"} {
		lines = append(lines, "~"+l+"~")
	}
	done := "✅ *Merged*, thanks!"
	if outcome != "merged" {
		done = "🚪 *Closed* without merging"
	}
	lines = append(lines, done)
	blocks = []any{
		map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": strings.Join(lines, "\n")}},
		map[string]any{"type": "context", "elements": []any{
			map[string]any{"type": "mrkdwn", "text": fmt.Sprintf("PR · <%s|Open on GitHub>", escURL(e.URL))},
		}},
	}
	verb := "was merged"
	if outcome != "merged" {
		verb = "was closed"
	}
	return fmt.Sprintf("%s %s: no approval needed any more", esc(e.Ref()), verb), blocks
}
