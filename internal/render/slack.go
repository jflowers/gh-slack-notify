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
	if e.Type == event.ReadyToMerge {
		head = fmt.Sprintf("%s %s %s · %s", Emoji[e.Type], link, e.Verb(), esc(e.Title))
	} else {
		head = fmt.Sprintf("%s *%s* %s %s · %s", Emoji[e.Type], esc(e.Actor), e.Verb(), link, esc(e.Title))
		if e.Type == event.Mention && e.ReviewState != "" {
			head += " _(mentions you)_"
		}
	}
	section := head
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
