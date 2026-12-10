package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// User is a GitHub account reference.
type User struct {
	Login string `json:"login"`
	Type  string `json:"type"` // "User", "Bot", "Organization"
}

// Notification is one thread from GET /notifications.
type Notification struct {
	ID        string    `json:"id"`
	Reason    string    `json:"reason"`
	UpdatedAt time.Time `json:"updated_at"`
	Subject   struct {
		Title string `json:"title"`
		URL   string `json:"url"`  // API URL of the issue/PR
		Type  string `json:"type"` // "Issue", "PullRequest", "Commit", ...
	} `json:"subject"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// Number returns the issue/PR number from the subject URL (0 if none).
func (n Notification) Number() int {
	i := strings.LastIndexByte(n.Subject.URL, '/')
	if i < 0 {
		return 0
	}
	v, _ := strconv.Atoi(n.Subject.URL[i+1:])
	return v
}

// NotificationsResult is one poll of the notifications feed.
type NotificationsResult struct {
	Threads      []Notification
	NotModified  bool
	LastModified string
	PollInterval time.Duration
}

// Notifications lists notification threads updated at or after since,
// including ones already marked read. ifModifiedSince is the previous
// response's Last-Modified; a 304 costs no rate limit.
func (c *Client) Notifications(ctx context.Context, since time.Time, ifModifiedSince string) (NotificationsResult, error) {
	q := url.Values{"all": {"true"}, "since": {since.UTC().Format(time.RFC3339)}, "per_page": {"50"}}
	hdr := http.Header{}
	if ifModifiedSince != "" {
		hdr.Set("If-Modified-Since", ifModifiedSince)
	}
	var res NotificationsResult
	next := c.url("/notifications", q)
	for pages := 0; next != "" && pages < 20; pages++ {
		var page []Notification
		r, err := c.do(ctx, http.MethodGet, next, nil, hdr, &page)
		if err != nil {
			return res, err
		}
		if pages == 0 {
			res.LastModified = r.LastModified
			res.PollInterval = r.PollInterval
			if r.Status == http.StatusNotModified {
				res.NotModified = true
				return res, nil
			}
		}
		res.Threads = append(res.Threads, page...)
		next = r.next
		hdr = nil // conditional header only applies to the first page
	}
	return res, nil
}

// Label is an issue/PR label.
type Label struct {
	Name string `json:"name"`
}

// Issue is an issue or PR as returned by the issues API.
type Issue struct {
	ID          int64     `json:"id"`
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	HTMLURL     string    `json:"html_url"`
	User        User      `json:"user"`
	Labels      []Label   `json:"labels"`
	State       string    `json:"state"`
	Draft       bool      `json:"draft"`
	CreatedAt   time.Time `json:"created_at"`
	PullRequest *struct{} `json:"pull_request"`
}

// IsPR reports whether the issue is a pull request.
func (i Issue) IsPR() bool { return i.PullRequest != nil }

// LabelNames returns the label names.
func (i Issue) LabelNames() []string {
	out := make([]string, len(i.Labels))
	for k, l := range i.Labels {
		out[k] = l.Name
	}
	return out
}

// Comment is an issue comment or a PR review (inline) comment.
type Comment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	User      User      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	ReviewID  int64     `json:"pull_request_review_id"` // inline comments only
}

// Review is a submitted PR review.
type Review struct {
	ID          int64     `json:"id"`
	Body        string    `json:"body"`
	HTMLURL     string    `json:"html_url"`
	User        User      `json:"user"`
	State       string    `json:"state"` // APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED, PENDING
	SubmittedAt time.Time `json:"submitted_at"`
}

// Issue fetches one issue or PR.
func (c *Client) Issue(ctx context.Context, repo string, n int) (Issue, error) {
	var out Issue
	_, err := c.get(ctx, fmt.Sprintf("/repos/%s/issues/%d", repo, n), nil, &out)
	return out, err
}

// IssueComments lists conversation comments updated at or after since.
func (c *Client) IssueComments(ctx context.Context, repo string, n int, since time.Time) ([]Comment, error) {
	return getAll[Comment](ctx, c, fmt.Sprintf("/repos/%s/issues/%d/comments", repo, n), sinceQuery(since))
}

// Reviews lists all reviews on a PR (the API has no since filter).
func (c *Client) Reviews(ctx context.Context, repo string, n int) ([]Review, error) {
	return getAll[Review](ctx, c, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, n), nil)
}

// ReviewComments lists inline review comments updated at or after since.
func (c *Client) ReviewComments(ctx context.Context, repo string, n int, since time.Time) ([]Comment, error) {
	return getAll[Comment](ctx, c, fmt.Sprintf("/repos/%s/pulls/%d/comments", repo, n), sinceQuery(since))
}

// Viewer is the authenticated user and what the token can do.
type Viewer struct {
	Login  string
	Scopes []string // empty for fine-grained or app tokens
}

// Viewer returns the token's user and classic scopes.
func (c *Client) Viewer(ctx context.Context) (Viewer, error) {
	var u User
	r, err := c.get(ctx, "/user", nil, &u)
	if err != nil {
		return Viewer{}, err
	}
	v := Viewer{Login: u.Login}
	for _, s := range strings.Split(r.Scopes, ",") {
		if s = strings.TrimSpace(s); s != "" {
			v.Scopes = append(v.Scopes, s)
		}
	}
	return v, nil
}

// OrgsResult is the token's visible orgs plus IDs hidden by SSO.
type OrgsResult struct {
	Logins       []string
	SSOBlockedID []string // org IDs from X-GitHub-SSO partial-results
}

// Orgs lists the user's orgs and reports orgs that need SSO authorization.
func (c *Client) Orgs(ctx context.Context) (OrgsResult, error) {
	var orgs []User
	r, err := c.get(ctx, "/user/orgs", url.Values{"per_page": {"100"}}, &orgs)
	if err != nil {
		return OrgsResult{}, err
	}
	var res OrgsResult
	for _, o := range orgs {
		res.Logins = append(res.Logins, o.Login)
	}
	if _, ids, ok := strings.Cut(r.SSOPartial, "organizations="); ok {
		for _, id := range strings.Split(ids, ",") {
			if id = strings.TrimSpace(id); id != "" {
				res.SSOBlockedID = append(res.SSOBlockedID, id)
			}
		}
	}
	return res, nil
}

// OrgLoginByID resolves an org ID to its login (best effort).
func (c *Client) OrgLoginByID(ctx context.Context, id string) (string, error) {
	var u User
	_, err := c.get(ctx, "/organizations/"+url.PathEscape(id), nil, &u)
	return u.Login, err
}

// sinceQuery builds ?since=…, omitted for the zero time (GitHub rejects year 1).
func sinceQuery(since time.Time) url.Values {
	if since.IsZero() {
		return nil
	}
	return url.Values{"since": {since.UTC().Format(time.RFC3339)}}
}

// PRDiff fetches a PR's unified diff, cut off after 1 MiB.
func (c *Client) PRDiff(ctx context.Context, repo string, n int) (string, error) {
	var b []byte
	hdr := http.Header{"Accept": {"application/vnd.github.diff"}}
	_, err := c.do(ctx, http.MethodGet, c.url(fmt.Sprintf("/repos/%s/pulls/%d", repo, n), nil), nil, hdr, &b)
	return string(b), err
}

// PRText fetches a PR's title and description.
func (c *Client) PRText(ctx context.Context, repo string, n int) (title, body string, err error) {
	is, err := c.Issue(ctx, repo, n)
	return is.Title, is.Body, err
}

// RequiredChecks lists the status checks a PR into branch must pass, by
// name: from the rulesets that apply to it, and from classic branch
// protection, as far as the token can read them. Neither needs admin.
func (c *Client) RequiredChecks(ctx context.Context, repo, branch string) ([]string, error) {
	var rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			Checks []struct {
				Context string `json:"context"`
			} `json:"required_status_checks"`
		} `json:"parameters"`
	}
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	path := fmt.Sprintf("/repos/%s/rules/branches/%s", repo, url.PathEscape(branch))
	// Branch rules aren't on every plan; without them only classic
	// protection can require a check.
	if _, err := c.get(ctx, path, url.Values{"per_page": {"100"}}, &rules); err != nil && !IsPlanLimited(err) {
		return nil, err
	}
	for _, r := range rules {
		if r.Type == "required_status_checks" {
			for _, ch := range r.Parameters.Checks {
				add(ch.Context)
			}
		}
	}
	var br struct {
		Protection struct {
			RequiredStatusChecks struct {
				Contexts []string `json:"contexts"`
			} `json:"required_status_checks"`
		} `json:"protection"`
	}
	if _, err := c.get(ctx, fmt.Sprintf("/repos/%s/branches/%s", repo, url.PathEscape(branch)), nil, &br); err != nil {
		return nil, err
	}
	for _, name := range br.Protection.RequiredStatusChecks.Contexts {
		add(name)
	}
	return out, nil
}
