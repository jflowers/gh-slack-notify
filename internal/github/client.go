// Package github is a small read-only GitHub REST + GraphQL client covering
// exactly what the notifier needs.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Client talks to the GitHub API with one token. It only ever sends GET
// requests, plus POST to /graphql for queries (never mutations).
type Client struct {
	BaseURL string // e.g. https://api.github.com
	Token   string
	HTTP    *http.Client
	// RetryDelays are the waits before retrying a gateway error (502, 503,
	// 504) or a network failure. GitHub's GraphQL search in particular
	// times out now and then and usually succeeds right after.
	RetryDelays []time.Duration
}

// New returns a client for baseURL with a sane timeout.
func New(baseURL, token string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: 30 * time.Second},

		RetryDelays: []time.Duration{2 * time.Second, 5 * time.Second},
	}
}

// APIError is a non-2xx response.
type APIError struct {
	Status  int
	Path    string
	Message string
	SSOURL  string // set when the org requires SAML SSO authorization for this token
	Reset   time.Time
}

func (e *APIError) Error() string {
	if e.SSOURL != "" {
		return fmt.Sprintf("GET %s: token not authorized for this org's SAML SSO (authorize at %s)", e.Path, e.SSOURL)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Path, e.Status, e.Message)
}

// IsSSO reports whether err is an SSO-authorization failure.
func IsSSO(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.SSOURL != ""
}

// IsUnauthorized reports whether GitHub rejected the token outright (401).
func IsUnauthorized(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusUnauthorized
}

// IsPlanLimited reports whether GitHub refused a feature the account's plan
// doesn't include, such as branch rules on a private repo under a free plan.
func IsPlanLimited(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusForbidden && strings.Contains(ae.Message, "Upgrade to GitHub")
}

// IsNotFound reports whether err is a 404.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// Response carries the headers callers care about.
type Response struct {
	Status       int
	LastModified string
	PollInterval time.Duration
	Scopes       string // X-OAuth-Scopes (classic tokens only)
	SSOPartial   string // X-GitHub-SSO "partial-results; organizations=…"
	next         string
}

// do sends one request, retrying gateway errors. Every request this client
// makes is a read (GETs, and GraphQL queries), so retrying is always safe.
func (c *Client) do(ctx context.Context, method, rawURL string, body []byte, hdr http.Header, out any) (*Response, error) {
	for attempt := 0; ; attempt++ {
		r, err := c.once(ctx, method, rawURL, body, hdr, out)
		if !retryable(ctx, err) || attempt >= len(c.RetryDelays) {
			return r, err
		}
		t := time.NewTimer(c.RetryDelays[attempt])
		select {
		case <-ctx.Done():
			t.Stop()
			return r, err
		case <-t.C:
		}
	}
}

func retryable(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status == http.StatusBadGateway || ae.Status == http.StatusServiceUnavailable || ae.Status == http.StatusGatewayTimeout
	}
	var de *decodeError
	return !errors.As(err, &de) // network trouble: retry; a body we can't parse: don't
}

type decodeError struct{ err error }

func (e *decodeError) Error() string { return e.err.Error() }
func (e *decodeError) Unwrap() error { return e.err }

func (c *Client) once(ctx context.Context, method, rawURL string, body []byte, hdr http.Header, out any) (*Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "gh-slack-notify")
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	r := &Response{
		Status:       resp.StatusCode,
		LastModified: resp.Header.Get("Last-Modified"),
		Scopes:       resp.Header.Get("X-OAuth-Scopes"),
		next:         nextLink(resp.Header.Get("Link")),
	}
	if sso := resp.Header.Get("X-GitHub-SSO"); strings.HasPrefix(sso, "partial-results") {
		r.SSOPartial = sso
	}
	if s := resp.Header.Get("X-Poll-Interval"); s != "" {
		var n int
		if _, err := fmt.Sscan(s, &n); err == nil && n > 0 {
			r.PollInterval = time.Duration(n) * time.Second
		}
	}
	if resp.StatusCode == http.StatusNotModified {
		return r, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		ae := &APIError{Status: resp.StatusCode, Path: req.URL.Path, Message: apiMessage(resp.StatusCode, b)}
		if sso := resp.Header.Get("X-GitHub-SSO"); strings.HasPrefix(sso, "required") {
			_, u, _ := strings.Cut(sso, "url=")
			ae.SSOURL = strings.TrimSpace(u)
			if ae.SSOURL == "" {
				ae.SSOURL = "github.com/settings/tokens"
			}
		}
		if s := resp.Header.Get("X-RateLimit-Reset"); s != "" {
			var n int64
			if _, err := fmt.Sscan(s, &n); err == nil {
				ae.Reset = time.Unix(n, 0)
			}
		}
		return r, ae
	}
	if raw, ok := out.(*[]byte); ok {
		// A raw body (a diff), read up to maxRaw bytes; the rest is dropped.
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxRaw))
		if err != nil {
			return r, err
		}
		*raw = b
		return r, nil
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return r, &decodeError{fmt.Errorf("%s: decode: %w", req.URL.Path, err)}
		}
	}
	return r, nil
}

// maxRaw caps a raw response body, such as a PR's diff.
const maxRaw = 1 << 20

func apiMessage(status int, b []byte) string {
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &m) == nil && m.Message != "" {
		return m.Message
	}
	s := strings.TrimSpace(string(b))
	if s == "" || strings.HasPrefix(s, "<") { // an HTML error page from the gateway
		return http.StatusText(status)
	}
	return s
}

var linkNext = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func nextLink(h string) string {
	if m := linkNext.FindStringSubmatch(h); m != nil {
		return m[1]
	}
	return ""
}

func (c *Client) url(path string, q url.Values) string {
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// get fetches one page into out.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) (*Response, error) {
	return c.do(ctx, http.MethodGet, c.url(path, q), nil, nil, out)
}

// getAll follows Link: rel="next" pages, appending into *out.
func getAll[T any](ctx context.Context, c *Client, path string, q url.Values) ([]T, error) {
	if q == nil {
		q = url.Values{}
	}
	q.Set("per_page", "100")
	next := c.url(path, q)
	var all []T
	for pages := 0; next != "" && pages < 50; pages++ {
		var page []T
		r, err := c.do(ctx, http.MethodGet, next, nil, nil, &page)
		if err != nil {
			return all, err
		}
		all = append(all, page...)
		next = r.next
	}
	return all, nil
}

// GraphQL runs a query (never a mutation) and decodes data into out.
func (c *Client) GraphQL(ctx context.Context, query string, vars map[string]any, out any) error {
	if strings.HasPrefix(strings.TrimSpace(query), "mutation") {
		return errors.New("graphql: mutations are not allowed")
	}
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	// merge-info-preview exposes PullRequest.mergeStateStatus.
	hdr := http.Header{
		"Content-Type": {"application/json"},
		"Accept":       {"application/vnd.github.merge-info-preview+json"},
	}
	if _, err := c.do(ctx, http.MethodPost, c.BaseURL+"/graphql", body, hdr, &env); err != nil {
		return err
	}
	if len(env.Errors) > 0 && len(env.Data) == 0 {
		return fmt.Errorf("graphql: %s", env.Errors[0].Message)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("graphql: decode: %w", err)
	}
	return nil
}
