// Package slack is a small Slack Web API client: just what a bot needs to
// post messages to channels and to one person's DM.
package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client calls the Slack Web API with a bot token (xoxb-…).
type Client struct {
	BaseURL string // default https://slack.com/api
	Token   string
	HTTP    *http.Client

	mu  sync.Mutex
	dms map[string]string // user ID → DM channel ID
}

// New returns a client for token.
func New(token string) *Client {
	return &Client{BaseURL: "https://slack.com/api", Token: token, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// Error is a Slack API failure: an "ok": false reply or an HTTP error.
type Error struct {
	Method     string
	Code       string        // Slack error code, e.g. "channel_not_found", or "http_503"
	RetryAfter time.Duration // set for rate limiting
}

func (e *Error) Error() string { return "slack " + e.Method + ": " + e.Code }

// permanent codes will fail the same way on every retry.
var permanent = map[string]bool{
	"channel_not_found": true, "not_in_channel": true, "is_archived": true,
	"user_not_found": true, "user_not_visible": true, "cannot_dm_bot": true,
	"invalid_blocks": true, "invalid_blocks_format": true, "msg_too_long": true,
	"no_text": true, "restricted_action": true, "too_many_attachments": true,
	"messages_tab_disabled": true, "dm_user_not_configured": true, "workspace_not_configured": true,
	// chat.update
	"message_not_found": true, "cant_update_message": true, "edit_window_closed": true,
	// incoming webhooks
	"no_service": true, "invalid_token": true, "channel_is_archived": true, "action_prohibited": true,
	"posting_to_general_channel_denied": true, "invalid_payload": true, "not_a_webhook_url": true,
	"webhook_not_configured": true, "http_403": true, "http_404": true, "http_410": true,
}

// auth codes mean the token itself is unusable; nothing will work until a human fixes it.
var auth = map[string]bool{
	"not_authed": true, "invalid_auth": true, "account_inactive": true,
	"token_revoked": true, "token_expired": true, "missing_scope": true, "no_permission": true,
}

// IsPermanent reports whether retrying err for the same destination is pointless.
func IsPermanent(err error) bool {
	var e *Error
	return errors.As(err, &e) && permanent[e.Code]
}

// IsAuth reports whether err means the bot token is bad or lacks a scope.
func IsAuth(err error) bool {
	var e *Error
	return errors.As(err, &e) && auth[e.Code]
}

// RetryAfter returns how long Slack asked us to wait, if it did.
func RetryAfter(err error) time.Duration {
	var e *Error
	if errors.As(err, &e) {
		return e.RetryAfter
	}
	return 0
}

func (c *Client) call(ctx context.Context, method string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	base := c.BaseURL
	if base == "" {
		base = "https://slack.com/api"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		if secs <= 0 {
			secs = 30
		}
		return &Error{Method: method, Code: "ratelimited", RetryAfter: time.Duration(secs) * time.Second}
	}
	if resp.StatusCode != http.StatusOK {
		return &Error{Method: method, Code: fmt.Sprintf("http_%d", resp.StatusCode)}
	}
	var env struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return fmt.Errorf("slack %s: bad response: %w", method, err)
	}
	if !env.OK {
		return &Error{Method: method, Code: env.Error}
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// Identity is who the token belongs to.
type Identity struct {
	Team   string `json:"team"`
	User   string `json:"user"`
	UserID string `json:"user_id"`
	BotID  string `json:"bot_id"`
}

// AuthTest checks the token.
func (c *Client) AuthTest(ctx context.Context) (Identity, error) {
	var id Identity
	err := c.call(ctx, "auth.test", struct{}{}, &id)
	return id, err
}

// OpenDM returns the DM channel between the bot and userID (cached).
func (c *Client) OpenDM(ctx context.Context, userID string) (string, error) {
	c.mu.Lock()
	ch, ok := c.dms[userID]
	c.mu.Unlock()
	if ok {
		return ch, nil
	}
	var out struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := c.call(ctx, "conversations.open", map[string]any{"users": userID}, &out); err != nil {
		return "", err
	}
	c.mu.Lock()
	if c.dms == nil {
		c.dms = map[string]string{}
	}
	c.dms[userID] = out.Channel.ID
	c.mu.Unlock()
	return out.Channel.ID, nil
}

// Message is one chat.postMessage.
type Message struct {
	Channel  string `json:"channel"`
	Text     string `json:"text"` // fallback for notifications and old clients
	Blocks   []any  `json:"blocks,omitempty"`
	ThreadTS string `json:"thread_ts,omitempty"`

	UnfurlLinks bool `json:"unfurl_links"`
	UnfurlMedia bool `json:"unfurl_media"`
}

// Posted is where a message landed.
type Posted struct {
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

// Post sends m.
func (c *Client) Post(ctx context.Context, m Message) (Posted, error) {
	var p Posted
	err := c.call(ctx, "chat.postMessage", m, &p)
	return p, err
}
