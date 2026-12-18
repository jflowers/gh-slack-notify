// Package fake is an in-memory GitHub for tests.
package fake

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/github"
)

// Thread is one issue/PR with its activity.
type Thread struct {
	Issue          github.Issue
	Comments       []github.Comment
	Reviews        []github.Review
	ReviewComments []github.Comment
	UpdatedAt      time.Time
}

// GitHub implements engine.GitHub over in-memory threads.
type GitHub struct {
	mu          sync.Mutex
	Threads     map[string]*Thread // key "owner/name#N"
	PRs         []github.PR
	ReviewReqs  []github.ReviewRequest // open review requests for the user
	Merges      []github.MergedPR      // the user's merged PRs
	MergedSince []time.Time            // the since of each MergedPRs call
	Errs        map[string]error       // key → error returned by Issue()
	Required    map[string][]string    // "owner/name@branch" → required check names
	RequiredErr error                  // returned by RequiredChecks
	RequiredN   int                    // RequiredChecks calls
	// Closed maps "owner/name#N" to a PR's state when it isn't OPEN
	// (CLOSED or MERGED), for PullRequest. A PR only here, not in PRs, is
	// one that has left the open-PR search.
	Closed map[string]string
	Calls  int
	PullN  int // PullRequest calls
}

func key(repo string, n int) string { return fmt.Sprintf("%s#%d", repo, n) }

// New returns an empty fake.
func New() *GitHub {
	return &GitHub{Threads: map[string]*Thread{}, Errs: map[string]error{}}
}

// Put adds or replaces a thread.
func (g *GitHub) Put(repo string, t *Thread) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Threads[key(repo, t.Issue.Number)] = t
}

func (g *GitHub) thread(repo string, n int) (*Thread, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Calls++
	if err := g.Errs[key(repo, n)]; err != nil {
		return nil, err
	}
	t, ok := g.Threads[key(repo, n)]
	if !ok {
		return nil, &github.APIError{Status: 404, Path: key(repo, n), Message: "Not Found"}
	}
	return t, nil
}

func (g *GitHub) Issue(_ context.Context, repo string, n int) (github.Issue, error) {
	t, err := g.thread(repo, n)
	if err != nil {
		return github.Issue{}, err
	}
	return t.Issue, nil
}

func (g *GitHub) IssueComments(_ context.Context, repo string, n int, since time.Time) ([]github.Comment, error) {
	t, err := g.thread(repo, n)
	if err != nil {
		return nil, err
	}
	var out []github.Comment
	for _, c := range t.Comments {
		if !c.CreatedAt.Before(since) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (g *GitHub) Reviews(_ context.Context, repo string, n int) ([]github.Review, error) {
	t, err := g.thread(repo, n)
	if err != nil {
		return nil, err
	}
	return t.Reviews, nil
}

func (g *GitHub) ReviewComments(_ context.Context, repo string, n int, since time.Time) ([]github.Comment, error) {
	t, err := g.thread(repo, n)
	if err != nil {
		return nil, err
	}
	var out []github.Comment
	for _, c := range t.ReviewComments {
		if !c.CreatedAt.Before(since) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (g *GitHub) Notifications(_ context.Context, since time.Time, _ string) (github.NotificationsResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var res github.NotificationsResult
	if err := g.Errs["notifications"]; err != nil {
		return res, err
	}
	keys := make([]string, 0, len(g.Threads))
	for k := range g.Threads {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t := g.Threads[k]
		if t.UpdatedAt.Before(since) {
			continue
		}
		var n github.Notification
		n.Repository.FullName = repoOf(k)
		n.Subject.Type = "Issue"
		if t.Issue.PullRequest != nil {
			n.Subject.Type = "PullRequest"
		}
		n.Subject.URL = fmt.Sprintf("https://api.github.com/repos/%s/issues/%d", repoOf(k), t.Issue.Number)
		n.UpdatedAt = t.UpdatedAt
		res.Threads = append(res.Threads, n)
	}
	return res, nil
}

func (g *GitHub) MyOpenPRs(_ context.Context, _ string, detail func(github.PR) bool) ([]github.PR, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := append([]github.PR(nil), g.PRs...)
	for i := range out { // mimic the client: details only where asked
		if detail == nil || !detail(out[i]) {
			out[i].Detailed, out[i].Mergeable, out[i].MergeStateStatus, out[i].ChecksState, out[i].HeadSHA = false, "", "", "", ""
			out[i].RequiredChecksState = ""
		} else {
			out[i].Detailed = true
		}
	}
	return out, nil
}

func repoOf(k string) string {
	for i := len(k) - 1; i >= 0; i-- {
		if k[i] == '#' {
			return k[:i]
		}
	}
	return k
}

func (g *GitHub) ReviewRequests(_ context.Context, _ string, _ bool) ([]github.ReviewRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.Errs["review_requests"]; err != nil {
		return nil, err
	}
	return append([]github.ReviewRequest(nil), g.ReviewReqs...), nil
}

func (g *GitHub) MergedPRs(_ context.Context, _ string, since time.Time) ([]github.MergedPR, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.MergedSince = append(g.MergedSince, since)
	if err := g.Errs["merged"]; err != nil {
		return nil, err
	}
	var out []github.MergedPR
	for _, m := range g.Merges {
		if !m.MergedAt.Before(since) {
			out = append(out, m)
		}
	}
	return out, nil
}

// RequiredChecks returns Required[repo@branch].
func (g *GitHub) RequiredChecks(_ context.Context, repo, branch string) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.RequiredN++
	if g.RequiredErr != nil {
		return nil, g.RequiredErr
	}
	return g.Required[repo+"@"+branch], nil
}

// PullRequest finds the PR in PRs, by "jflowers", open unless Closed
// says otherwise, or answers 404.
func (g *GitHub) PullRequest(_ context.Context, repo string, n int) (github.OnePR, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.PullN++
	if err := g.Errs["pull_request"]; err != nil {
		return github.OnePR{}, err
	}
	for _, p := range g.PRs {
		if p.Repo == repo && p.Number == n {
			st := "OPEN"
			if s, ok := g.Closed[key(repo, n)]; ok {
				st = s
			}
			if p.URL == "" {
				p.URL = fmt.Sprintf("https://github.com/%s/pull/%d", repo, n)
			}
			return github.OnePR{PR: p, State: st, Author: "jflowers"}, nil
		}
	}
	if st, ok := g.Closed[key(repo, n)]; ok {
		return github.OnePR{PR: github.PR{Repo: repo, Number: n, URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, n)},
			State: st, Author: "jflowers"}, nil
	}
	return github.OnePR{}, &github.APIError{Status: 404, Path: key(repo, n), Message: "Not Found"}
}
