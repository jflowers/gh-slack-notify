package render

import (
	"fmt"
	"strings"

	"github.com/jflowers/gh-slack-notify/internal/event"
)

// ExcerptLen is how much of a comment a Slack message quotes.
const ExcerptLen = 300

// Slack returns the plain-text fallback and Block Kit blocks for e:
//
//	💬 *alice* commented on <url|complytime/complyctl#412> · Add OSCAL export
//	> I think the export should default to JSON because…
//	PR · 2 inline comments · Open on GitHub
//
// Links are plain mrkdwn rather than buttons, because a button would need
// Slack interactivity, which this app doesn't have.
func Slack(e event.Event) (text string, blocks []any) {
	link := fmt.Sprintf("<%s|%s>", escURL(e.URL), esc(e.Ref()))
	var head string
	switch {
	case e.Type == event.ReadyToMerge:
		head = fmt.Sprintf("%s %s %s · %s", Emoji[e.Type], link, e.Verb(), esc(e.Title))
	case e.Type == event.NeedsMaintainer:
		head = nudgeLine(e, slackPing(e.Ping), link) + "\n_" + esc(e.Title) + "_" + authorLine(e)
	case e.Type == event.Merged && e.Actor == "":
		head = fmt.Sprintf("%s %s was merged%s · %s", Emoji[e.Type], link, esc(mergedVia(e)), esc(e.Title))
	case e.Type == event.ReviewRequested && e.Actor == "":
		head = fmt.Sprintf("%s Your review was requested on %s · %s%s", Emoji[e.Type], link, esc(e.Title), esc(viaTeam(e)))
	default:
		head = fmt.Sprintf("%s *%s* %s %s · %s", Emoji[e.Type], esc(e.Actor), e.Verb(), link, esc(e.Title))
		if e.Type == event.Mention && e.ReviewState != "" {
			head += " _(mentions you)_"
		}
		head += esc(viaTeam(e) + mergedVia(e))
	}
	section := head
	if e.Type == event.NeedsMaintainer && e.Summary != "" {
		section += "\n>📝 " + esc(Excerpt(e.Summary, ExcerptLen+100))
	}
	if ex := Excerpt(e.Body, ExcerptLen); ex != "" {
		section += "\n>" + esc(ex)
	}
	blocks = append(blocks, map[string]any{
		"type": "section",
		"text": map[string]any{"type": "mrkdwn", "text": section},
	})

	var ctx []string
	kind := "Issue"
	if e.Kind == event.PR {
		kind = "PR"
		if e.Draft {
			kind = "Draft PR"
		}
	}
	ctx = append(ctx, kind)
	if e.InlineCount > 0 {
		ctx = append(ctx, fmt.Sprintf("%d inline comment%s", e.InlineCount, plural(e.InlineCount)))
	}
	ctx = append(ctx, fmt.Sprintf("<%s|Open on GitHub>", escURL(e.URL)))
	blocks = append(blocks, map[string]any{
		"type":     "context",
		"elements": []any{map[string]any{"type": "mrkdwn", "text": strings.Join(ctx, " · ")}},
	})

	// The fallback is what push notifications show, so it's the headline.
	// A nudge's fallback carries the real mention, so the group is pinged.
	if e.Type == event.NeedsMaintainer {
		return fmt.Sprintf("%s %s: %s needs a maintainer's approval%s", Emoji[e.Type], slackPing(e.Ping), esc(e.Ref()), authorLine(e)), blocks
	}
	return Headline(e), blocks
}

// esc escapes the three characters Slack mrkdwn treats specially. It also
// defuses <!channel>, <@U…> and friends arriving from GitHub text.
func esc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// escURL keeps a URL from breaking out of a <url|label> link.
func escURL(s string) string {
	return strings.NewReplacer("|", "%7C", ">", "%3E", "<", "%3C").Replace(s)
}

// DigestMax is how many events a digest lists before "…and N more".
const DigestMax = 40

// SlackDigest summarizes events held by quiet hours, one line each, oldest
// first, grouped under their issue or PR:
//
//	🌙 While you were away: 7 GitHub events on 3 items
//	*<url|o/r#12>* Fix the thing
//	  ✅ alice approved · 💬 bob commented
func SlackDigest(evs []event.Event) (text string, blocks []any) {
	type group struct {
		ref, url, title string
		lines           []string
	}
	var groups []*group
	byRef := map[string]*group{}
	shown := 0
	for _, e := range evs {
		g := byRef[e.Ref()]
		if g == nil {
			url := e.URL
			if i := strings.IndexByte(url, '#'); i >= 0 {
				url = url[:i] // the item, not one comment on it
			}
			g = &group{ref: e.Ref(), url: url, title: e.Title}
			byRef[e.Ref()] = g
			groups = append(groups, g)
		}
		if shown >= DigestMax {
			continue
		}
		shown++
		var line string
		switch {
		case e.Type == event.ReadyToMerge || e.Type == event.NeedsMaintainer:
			line = fmt.Sprintf("%s <%s|%s>", Emoji[e.Type], escURL(e.URL), e.Verb())
		case e.Type == event.Merged && e.Actor == "":
			line = fmt.Sprintf("%s <%s|merged%s>", Emoji[e.Type], escURL(e.URL), esc(mergedVia(e)))
		case e.Actor == "":
			line = fmt.Sprintf("%s <%s|review requested>", Emoji[e.Type], escURL(e.URL))
		default:
			line = fmt.Sprintf("%s <%s|%s %s%s>", Emoji[e.Type], escURL(e.URL), esc(e.Actor), shortVerb(e), esc(mergedVia(e)))
		}
		g.lines = append(g.lines, line)
	}
	text = fmt.Sprintf("🌙 While you were away: %d GitHub event%s on %d item%s", len(evs), plural(len(evs)), len(groups), plural(len(groups)))
	blocks = append(blocks, map[string]any{
		"type": "section",
		"text": map[string]any{"type": "mrkdwn", "text": "*" + esc(text) + "*"},
	})
	// One section per item keeps each well under Slack's 3000-character
	// limit; Slack allows 50 blocks, so cap the items too.
	const maxItems = 45
	listed := 0
	for i, g := range groups {
		if i == maxItems {
			break
		}
		if len(g.lines) == 0 {
			continue
		}
		listed += len(g.lines)
		body := fmt.Sprintf("*<%s|%s>* %s\n%s", escURL(g.url), esc(g.ref), esc(g.title), strings.Join(g.lines, " · "))
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{"type": "mrkdwn", "text": truncate(body, 2900)},
		})
	}
	if more := len(evs) - listed; more > 0 {
		blocks = append(blocks, map[string]any{
			"type":     "context",
			"elements": []any{map[string]any{"type": "mrkdwn", "text": fmt.Sprintf("…and %d more event%s not shown", more, plural(more))}},
		})
	}
	return text, blocks
}

// shortVerb is the verb without "on", for digest lines: "alice approved".
func shortVerb(e event.Event) string {
	v := strings.TrimSuffix(e.Verb(), " on")
	if v == "mentioned you" || e.Type != event.Mention || e.ReviewState == "" {
		return v
	}
	return v + " (mentions you)"
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
