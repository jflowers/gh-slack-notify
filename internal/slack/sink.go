package slack

import (
	"context"
	"errors"
	"strings"

	"github.com/jflowers/gh-slack-notify/internal/engine"
	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/render"
)

// Sink delivers events to routes: "dm" (the configured user's DM with the
// bot), "#name", a channel ID, "webhook:<name>", or "<workspace>:<channel>"
// for a channel in another workspace.
type Sink struct {
	Client     *Client
	DMUser     string
	Webhooks   map[string]string  // webhook name -> incoming webhook URL (secret)
	Workspaces map[string]*Client // workspace name -> a client with its bot token
}

// post sends a message to route: through its webhook for a webhook route,
// else to the channel ch with the bot token.
func (s *Sink) post(ctx context.Context, route, ch string, m Message) (Posted, error) {
	if name := WebhookName(route); name != "" {
		url := s.Webhooks[name]
		if url == "" {
			return Posted{}, &Error{Method: "webhook", Code: "webhook_not_configured"}
		}
		// No ts: later events for the item start a fresh message.
		return Posted{Channel: route}, s.Client.PostWebhook(ctx, url, m)
	}
	c, ch, err := s.client(route, ch)
	if err != nil {
		return Posted{}, err
	}
	m.Channel = ch
	return c.Post(ctx, m)
}

// Channel resolves a route to something chat.postMessage accepts.
func (s *Sink) Channel(ctx context.Context, route string) (string, error) {
	if route == "dm" {
		if s.DMUser == "" {
			return "", &Error{Method: "route dm", Code: "dm_user_not_configured"}
		}
		return s.Client.OpenDM(ctx, s.DMUser)
	}
	return route, nil // "#name", channel IDs, webhook and workspace routes pass as-is
}

// Strike edits a nudge already posted to route (in channel, at ts) to
// show it's settled: struck through, with the PR's outcome ("merged" or
// "closed") and no pings. Webhook posts can't be edited.
func (s *Sink) Strike(ctx context.Context, e event.Event, outcome, route, channel, ts string) error {
	if WebhookName(route) != "" {
		return &Error{Method: "chat.update", Code: "cant_update_message"}
	}
	c, ch, err := s.client(route, channel)
	if err != nil {
		return err
	}
	text, blocks := render.SlackStruck(e, outcome)
	return c.Update(ctx, Message{Channel: ch, Text: text, Blocks: blocks}, ts)
}

// Deliver posts e to route, as a reply under thread when it's set, and
// returns where it landed.
func (s *Sink) Deliver(ctx context.Context, e event.Event, route string, thread engine.Thread) (channel, ts string, err error) {
	ch := thread.Channel
	if thread.TS == "" || ch == "" {
		if ch, err = s.Channel(ctx, route); err != nil {
			return "", "", err
		}
		thread.TS = ""
	}
	text, blocks := render.Slack(e)
	p, err := s.post(ctx, route, ch, Message{Text: text, Blocks: blocks, ThreadTS: thread.TS})
	return p.Channel, p.TS, err
}

// DeliverDigest posts one summary of the events quiet hours held.
func (s *Sink) DeliverDigest(ctx context.Context, route string, evs []event.Event) (channel, ts string, err error) {
	ch, err := s.Channel(ctx, route)
	if err != nil {
		return "", "", err
	}
	text, blocks := render.SlackDigest(evs)
	p, err := s.post(ctx, route, ch, Message{Text: text, Blocks: blocks})
	return p.Channel, p.TS, err
}

// Test posts a plain test message to route.
func (s *Sink) Test(ctx context.Context, route, text string) (Posted, error) {
	ch, err := s.Channel(ctx, route)
	if err != nil {
		return Posted{}, err
	}
	return s.post(ctx, route, ch, Message{Text: text})
}

// Describe gives a short hint for common setup errors.
func Describe(err error) string {
	var e *Error
	if !errors.As(err, &e) {
		return err.Error()
	}
	hint := map[string]string{
		"not_in_channel":           "invite the bot to the channel (/invite @your-app)",
		"channel_not_found":        "no such channel, or it's private and the bot isn't in it",
		"missing_scope":            "the bot token needs chat:write and im:write",
		"invalid_auth":             "the bot token is wrong or was revoked",
		"dm_user_not_configured":   `set slack.dm_user to your Slack member ID to use route "dm"`,
		"webhook_not_configured":   "no URL stored for this webhook route (see README: Webhook routes)",
		"workspace_not_configured": "no bot token stored for this route's workspace (see README: Workspace routes)",
		"no_service":               "the webhook was deleted or its app uninstalled; add a new one and store its URL",
		"invalid_token":            "the webhook was revoked; add a new one and store its URL",
		"channel_is_archived":      "the webhook's channel is archived",
		"action_prohibited":        "a workspace admin restricted this webhook's channel",
	}[e.Code]
	if hint == "" {
		return err.Error()
	}
	return strings.Join([]string{err.Error(), hint}, ": ")
}
