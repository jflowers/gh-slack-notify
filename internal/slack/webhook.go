package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// WebhookPrefix marks a route that posts through an incoming webhook:
// "webhook:<name>". Each webhook is tied to one channel in one workspace
// when it's created, so it reaches workspaces the bot token can't (say, a
// work Enterprise workspace), at the cost of threading: a webhook post
// reports no message ts.
const WebhookPrefix = "webhook:"

// WebhookName returns the name in a webhook route, or "" if it isn't one.
func WebhookName(route string) string {
	if !strings.HasPrefix(route, WebhookPrefix) {
		return ""
	}
	return strings.TrimPrefix(route, WebhookPrefix)
}

// ValidWebhookURL reports whether u is a Slack incoming webhook URL. Only
// those are accepted, so a misplaced secret can't send messages elsewhere.
func ValidWebhookURL(u string) bool {
	return strings.HasPrefix(u, "https://hooks.slack.com/services/") ||
		strings.HasPrefix(u, "https://hooks.slack.com/triggers/")
}

// PostWebhook sends m to an incoming webhook URL. m.Channel and m.ThreadTS
// are ignored: the webhook picks its channel, and can't reply in threads.
func (c *Client) PostWebhook(ctx context.Context, url string, m Message) error {
	const method = "webhook"
	if !webhookAllowed(url) {
		return &Error{Method: method, Code: "not_a_webhook_url"}
	}
	body, err := json.Marshal(struct {
		Text        string `json:"text"`
		Blocks      []any  `json:"blocks,omitempty"`
		UnfurlLinks bool   `json:"unfurl_links"`
		UnfurlMedia bool   `json:"unfurl_media"`
	}{m.Text, m.Blocks, false, false})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		// The URL is a secret; never let it reach logs or alerts.
		return fmt.Errorf("slack webhook: request failed: %s", strings.ReplaceAll(err.Error(), url, "<webhook>"))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	text := strings.TrimSpace(string(b))
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		if secs <= 0 {
			secs = 30
		}
		return &Error{Method: method, Code: "ratelimited", RetryAfter: time.Duration(secs) * time.Second}
	case resp.StatusCode == http.StatusOK && (text == "ok" || text == ""):
		return nil
	case text != "" && !strings.ContainsAny(text, " <{"):
		return &Error{Method: method, Code: text} // e.g. no_service, channel_is_archived
	}
	return &Error{Method: method, Code: fmt.Sprintf("http_%d", resp.StatusCode)}
}

// webhookAllowed is ValidWebhookURL; tests point it at a local server.
var webhookAllowed = ValidWebhookURL
