// Package render formats events for humans. The Slack Block Kit renderer
// arrives in M2; this is the plain-text form used by --dry-run and explain.
package render

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/rules"
)

// Emoji per event type, as in the spec.
var Emoji = map[event.Type]string{
	event.Mention:          "👋",
	event.Comment:          "💬",
	event.ChangesRequested: "🛑",
	event.Approved:         "✅",
	event.ReadyToMerge:     "🚀",
	event.ReviewRequested:  "👀",
	event.Merged:           "🟣",
	event.NeedsMaintainer:  "🙏",
}

// Headline is the one-line summary of an event.
func Headline(e event.Event) string {
	if e.Type == event.ReadyToMerge {
		return fmt.Sprintf("%s %s %q %s", Emoji[e.Type], e.Ref(), e.Title, e.Verb())
	}
	if e.Type == event.NeedsMaintainer {
		return fmt.Sprintf("%s %s: %s %q %s", Emoji[e.Type], pingLabel(e.Ping), e.Ref(), e.Title, e.Verb())
	}
	if e.Type == event.Merged && e.Actor == "" {
		return fmt.Sprintf("%s %s %q was merged%s", Emoji[e.Type], e.Ref(), e.Title, mergedVia(e))
	}
	if e.Type == event.ReviewRequested && e.Actor == "" {
		return fmt.Sprintf("%s Your review was requested on %s %q%s", Emoji[e.Type], e.Ref(), e.Title, viaTeam(e))
	}
	s := fmt.Sprintf("%s @%s %s %s %q", Emoji[e.Type], e.Actor, e.Verb(), e.Ref(), e.Title)
	s += viaTeam(e) + mergedVia(e)
	if e.Type == event.Mention && e.ReviewState != "" { // e.g. "approved … (mentions you)"
		s += " (mentions you)"
	}
	if e.InlineCount > 0 {
		s += fmt.Sprintf(" · %d inline comment%s", e.InlineCount, plural(e.InlineCount))
	}
	return s
}

// Excerpt collapses whitespace and cuts body to about n characters.
func Excerpt(body string, n int) string {
	s := strings.Join(strings.Fields(body), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n])) + "…"
}

// Outcome renders an event and its decision as an indented block.
func Outcome(e event.Event, d rules.Decision) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s] %s\n", e.Type, Headline(e))
	fmt.Fprintf(&b, "    %s  (%s)\n", e.URL, e.At.Local().Format("2006-01-02 15:04"))
	if ex := Excerpt(e.Body, 300); ex != "" {
		fmt.Fprintf(&b, "    > %s\n", ex)
	}
	switch {
	case d.Notify && !d.HeldUntil.IsZero():
		fmt.Fprintf(&b, "    → held for the digest at %s, to %s", d.HeldUntil.Local().Format("Mon 15:04"), strings.Join(d.Route, ", "))
	case d.Notify:
		fmt.Fprintf(&b, "    → send to %s", strings.Join(d.Route, ", "))
		if !d.Quiet.Off() {
			fmt.Fprintf(&b, " (quiet hours %s)", d.Quiet)
		}
	default:
		fmt.Fprintf(&b, "    ✗ muted: %s", d.Reason)
	}
	if len(d.Matched) > 0 {
		fmt.Fprintf(&b, "  [rules: %s]", strings.Join(d.Matched, "; "))
	}
	b.WriteString("\n")
	return b.String()
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// viaTeam is " (via @org/team)" for a team review request.
func viaTeam(e event.Event) string {
	if e.Team == "" {
		return ""
	}
	return " (via @" + e.Team + ")"
}

// mergedVia notes a merge GitHub made through auto-merge or a merge queue.
func mergedVia(e event.Event) string {
	if e.MergedVia == "" {
		return ""
	}
	return " (" + e.MergedVia + ")"
}
