package slack

import (
	"context"
	"regexp"
)

// workspaceRoute is "<workspace>:<channel>": a channel in another Slack
// workspace, reached with that workspace's own bot token. Unlike a webhook
// route, its messages have a ts, so they thread and can be edited later.
var workspaceRoute = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,40}):(#[a-z0-9][a-z0-9_-]{0,79}|[CG][A-Z0-9]{6,})$`)

// WorkspaceRoute splits a "<workspace>:<channel>" route. ok is false for
// any other route, webhook routes included.
func WorkspaceRoute(route string) (workspace, channel string, ok bool) {
	m := workspaceRoute.FindStringSubmatch(route)
	if m == nil || m[1] == "webhook" {
		return "", "", false
	}
	return m[1], m[2], true
}

// client returns the client that posts to route, and the channel to name
// in the call: the bot token's own for ordinary routes, the workspace's
// for a workspace route.
func (s *Sink) client(route, ch string) (*Client, string, error) {
	ws, wch, ok := WorkspaceRoute(route)
	if !ok {
		return s.Client, ch, nil
	}
	c := s.Workspaces[ws]
	if c == nil {
		return nil, "", &Error{Method: "route " + route, Code: "workspace_not_configured"}
	}
	if ch == route || ch == "" {
		ch = wch
	}
	return c, ch, nil
}

// Update replaces the text of a message the bot posted (chat.update).
func (c *Client) Update(ctx context.Context, m Message, ts string) error {
	in := map[string]any{"channel": m.Channel, "ts": ts, "text": m.Text}
	if m.Blocks != nil {
		in["blocks"] = m.Blocks
	}
	return c.call(ctx, "chat.update", in, nil)
}
