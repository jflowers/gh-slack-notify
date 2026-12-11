package github

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// PR is one of the user's open pull requests with its merge readiness.
//
// Fetching mergeability is slow (GitHub computes it per PR), so MyOpenPRs
// fetches it only for PRs the caller asks about; the rest have Detailed=false
// and empty Mergeable/MergeStateStatus/ChecksState/RequiredChecksState/HeadSHA.
type PR struct {
	ID             string // GraphQL node ID
	Repo           string
	Number         int
	Title          string
	URL            string
	Draft          bool
	ReviewDecision string // APPROVED, CHANGES_REQUESTED, REVIEW_REQUIRED, or "" (reviews not required)
	Approvals      int    // latest opinionated reviews that approve
	ChangesReqs    int    // latest opinionated reviews that request changes
	Labels         []string

	Detailed         bool
	Mergeable        string // MERGEABLE, CONFLICTING, UNKNOWN
	MergeStateStatus string // CLEAN, BLOCKED, BEHIND, DIRTY, UNSTABLE, HAS_HOOKS, DRAFT, UNKNOWN
	ChecksState      string // SUCCESS, FAILURE, PENDING, ERROR, EXPECTED, or "" (no checks)
	// RequiredChecksState is like ChecksState, but counts only the checks
	// branch protection or rulesets require: SUCCESS, FAILURE, PENDING,
	// EXPECTED (a required status hasn't reported yet), or "" (none
	// required). Past 100 checks it falls back to ChecksState.
	RequiredChecksState string
	// ChecksRunning counts checks of any kind, required or not, that are
	// still queued or running. Past 100 checks it is 1 while the whole
	// rollup is PENDING, else 0. It holds a nudge only while RequiredKnown
	// is false.
	ChecksRunning int
	// CheckNames are the names of the checks that exist so far (CheckRun
	// names and StatusContext contexts), nil past 100 checks.
	CheckNames []string
	// MissingRequired lists required checks (by the repo's rules for
	// BaseRef) that haven't appeared yet: a job GitHub creates only once
	// the jobs it needs have finished leaves no trace until then. The
	// engine fills it in; MyOpenPRs doesn't.
	MissingRequired []string
	// RequiredKnown says the engine read the repo's required check names,
	// so MissingRequired is complete. Then checks that aren't required
	// can't hold a nudge, even while they run (or hang).
	RequiredKnown bool
	BaseRef       string
	HeadSHA       string
	// UnresolvedThreads counts open review threads (any author). Past the
	// first 100 threads, the rest are read only while none is open yet,
	// so a busy PR may undercount, but never counts 0 wrongly. A PR with
	// more than maxThreadPages pages counts as 1, to stay on the safe side.
	UnresolvedThreads int
}

// A search page of 100 with cheap fields took ~8 s, close to GitHub's 10 s
// GraphQL limit, and sometimes came back 502; pages of 40 stay well under.
// mergeStateStatus and check rollups made even 50-PR pages time out, so
// those come from a second, targeted query.
const myPRsQuery = `query($q: String!, $after: String) {
  search(query: $q, type: ISSUE, first: 40, after: $after) {
    pageInfo { hasNextPage endCursor }
    nodes {
      ... on PullRequest {
        id number title url isDraft reviewDecision
        repository { nameWithOwner }
        labels(first: 20) { nodes { name } }
        latestOpinionatedReviews(first: 20) { nodes { state } }
      }
    }
  }
}`

// prDetailFields are the merge details read for one PR. %[1]s names the
// variable holding its ID: isRequired needs the PR, and can't take it from
// the node it sits in, so each PR gets its own aliased node and variable.
const prDetailFields = `... on PullRequest {
      id mergeable mergeStateStatus headRefOid baseRefName
      commits(last: 1) { nodes { commit { statusCheckRollup { state
        contexts(first: 100) { pageInfo { hasNextPage } nodes {
          ... on CheckRun { name status conclusion isRequired(pullRequestId: $%[1]s) }
          ... on StatusContext { context state isRequired(pullRequestId: $%[1]s) }
        } }
      } } } }
      reviewThreads(first: 100) { pageInfo { hasNextPage endCursor } nodes { isResolved } }
    }`

// prDetailQuery reads the merge details of n PRs, given as $id0..$id<n-1>,
// into p0..p<n-1>.
func prDetailQuery(n int) string {
	var vars, body strings.Builder
	for i := range n {
		if i > 0 {
			vars.WriteString(", ")
		}
		fmt.Fprintf(&vars, "$id%d: ID!", i)
		fmt.Fprintf(&body, "  p%d: node(id: $id%d) { %s }\n", i, i, fmt.Sprintf(prDetailFields, fmt.Sprintf("id%d", i)))
	}
	return "query(" + vars.String() + ") {\n" + body.String() + "}"
}

// prThreadsQuery reads further pages of one PR's review threads.
const prThreadsQuery = `query($id: ID!, $after: String) {
  node(id: $id) {
    ... on PullRequest {
      reviewThreads(first: 100, after: $after) { pageInfo { hasNextPage endCursor } nodes { isResolved } }
    }
  }
}`

// maxThreadPages bounds how many pages of review threads one PR may cost.
const maxThreadPages = 10

type threadPage struct {
	PageInfo struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
	Nodes []struct {
		IsResolved bool `json:"isResolved"`
	} `json:"nodes"`
}

func (t threadPage) unresolved() int {
	n := 0
	for _, x := range t.Nodes {
		if !x.IsResolved {
			n++
		}
	}
	return n
}

// moreUnresolved reads a PR's review threads after the first page until it
// finds an open one or runs out. It returns how many it found open.
func (c *Client) moreUnresolved(ctx context.Context, id string, page threadPage) (int, error) {
	for i := 1; page.PageInfo.HasNextPage; i++ {
		if i >= maxThreadPages {
			return 1, nil
		}
		var data struct {
			Node struct {
				ReviewThreads threadPage `json:"reviewThreads"`
			} `json:"node"`
		}
		if err := c.GraphQL(ctx, prThreadsQuery, map[string]any{"id": id, "after": page.PageInfo.EndCursor}, &data); err != nil {
			return 0, err
		}
		page = data.Node.ReviewThreads
		if n := page.unresolved(); n > 0 {
			return n, nil
		}
	}
	return 0, nil
}

// MyOpenPRs returns every open, unarchived PR authored by login. Merge
// details are fetched for the PRs where detail(pr) is true.
func (c *Client) MyOpenPRs(ctx context.Context, login string, detail func(PR) bool) ([]PR, error) {
	type node struct {
		ID             string `json:"id"`
		Number         int    `json:"number"`
		Title          string `json:"title"`
		URL            string `json:"url"`
		IsDraft        bool   `json:"isDraft"`
		ReviewDecision string `json:"reviewDecision"`
		Repository     struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
		Labels struct {
			Nodes []struct {
				Name string `json:"name"`
			} `json:"nodes"`
		} `json:"labels"`
		Reviews struct {
			Nodes []struct {
				State string `json:"state"`
			} `json:"nodes"`
		} `json:"latestOpinionatedReviews"`
	}
	var out []PR
	vars := map[string]any{"q": fmt.Sprintf("is:pr is:open archived:false author:%s", login)}
	for page := 0; page < 10; page++ {
		var data struct {
			Search struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []node `json:"nodes"`
			} `json:"search"`
		}
		if err := c.GraphQL(ctx, myPRsQuery, vars, &data); err != nil {
			return out, err
		}
		for _, n := range data.Search.Nodes {
			if n.ID == "" {
				continue // non-PR node or one hidden by SSO
			}
			pr := PR{
				ID: n.ID, Repo: n.Repository.NameWithOwner, Number: n.Number, Title: n.Title, URL: n.URL,
				Draft: n.IsDraft, ReviewDecision: n.ReviewDecision,
			}
			for _, l := range n.Labels.Nodes {
				pr.Labels = append(pr.Labels, l.Name)
			}
			for _, r := range n.Reviews.Nodes {
				switch r.State {
				case "APPROVED":
					pr.Approvals++
				case "CHANGES_REQUESTED":
					pr.ChangesReqs++
				}
			}
			out = append(out, pr)
		}
		if !data.Search.PageInfo.HasNextPage {
			break
		}
		vars["after"] = data.Search.PageInfo.EndCursor
	}

	var want []string
	idx := map[string]int{}
	for i, pr := range out {
		if detail != nil && detail(pr) {
			want = append(want, pr.ID)
			idx[pr.ID] = i
		}
	}
	for start := 0; start < len(want); start += 20 {
		end := min(start+20, len(want))
		if err := c.prDetails(ctx, want[start:end], out, idx); err != nil {
			return out, err
		}
	}
	return out, nil
}

type checkRollup struct {
	State    string `json:"state"`
	Contexts struct {
		PageInfo struct {
			HasNextPage bool `json:"hasNextPage"`
		} `json:"pageInfo"`
		Nodes []struct {
			Name       string `json:"name"`       // CheckRun
			Context    string `json:"context"`    // StatusContext
			Status     string `json:"status"`     // CheckRun
			Conclusion string `json:"conclusion"` // CheckRun
			State      string `json:"state"`      // StatusContext
			IsRequired bool   `json:"isRequired"`
		} `json:"nodes"`
	} `json:"contexts"`
}

// required sums up the required checks: FAILURE if any failed, else
// PENDING if any hasn't finished, else SUCCESS; "" if none is required.
func (r *checkRollup) required() string {
	if r == nil {
		return ""
	}
	if r.Contexts.PageInfo.HasNextPage {
		return r.State // too many to read them all: judge by every check
	}
	rank := map[string]int{"": 0, "SUCCESS": 1, "PENDING": 2, "FAILURE": 3}
	worst := ""
	for _, c := range r.Contexts.Nodes {
		if !c.IsRequired {
			continue
		}
		var s string
		switch {
		case c.Status != "" && c.Status != "COMPLETED":
			s = "PENDING"
		case c.Status != "": // a finished CheckRun
			switch c.Conclusion {
			case "SUCCESS", "NEUTRAL", "SKIPPED":
				s = "SUCCESS"
			default:
				s = "FAILURE"
			}
		case c.State == "SUCCESS":
			s = "SUCCESS"
		case c.State == "PENDING" || c.State == "EXPECTED":
			s = "PENDING"
		default:
			s = "FAILURE"
		}
		if rank[s] > rank[worst] {
			worst = s
		}
	}
	// A required status that hasn't reported has no context to read, but
	// turns the rollup EXPECTED.
	if r.State == "EXPECTED" && worst != "FAILURE" {
		return "EXPECTED"
	}
	return worst
}

// names lists the checks that exist, or nil past 100 (can't see them all).
func (r *checkRollup) names() []string {
	if r == nil || r.Contexts.PageInfo.HasNextPage {
		return nil
	}
	var out []string
	for _, c := range r.Contexts.Nodes {
		if c.Name != "" {
			out = append(out, c.Name)
		} else if c.Context != "" {
			out = append(out, c.Context)
		}
	}
	return out
}

// running counts the checks, required or not, that haven't finished.
func (r *checkRollup) running() int {
	if r == nil {
		return 0
	}
	if r.Contexts.PageInfo.HasNextPage {
		if r.State == "PENDING" {
			return 1
		}
		return 0
	}
	n := 0
	for _, c := range r.Contexts.Nodes {
		switch {
		case c.Status != "": // CheckRun
			if c.Status != "COMPLETED" {
				n++
			}
		case c.State == "PENDING" || c.State == "EXPECTED": // StatusContext
			n++
		}
	}
	return n
}

func (c *Client) prDetails(ctx context.Context, ids []string, out []PR, idx map[string]int) error {
	type node struct {
		ID               string `json:"id"`
		Mergeable        string `json:"mergeable"`
		MergeStateStatus string `json:"mergeStateStatus"`
		HeadRefOid       string `json:"headRefOid"`
		BaseRefName      string `json:"baseRefName"`
		Commits          struct {
			Nodes []struct {
				Commit struct {
					StatusCheckRollup *checkRollup `json:"statusCheckRollup"`
				} `json:"commit"`
			} `json:"nodes"`
		} `json:"commits"`
		ReviewThreads threadPage `json:"reviewThreads"`
	}
	vars := map[string]any{}
	for i, id := range ids {
		vars[fmt.Sprintf("id%d", i)] = id
	}
	var data map[string]*node
	if err := c.GraphQL(ctx, prDetailQuery(len(ids)), vars, &data); err != nil {
		return err
	}
	for j, id := range ids {
		n := data[fmt.Sprintf("p%d", j)]
		i, ok := idx[id]
		if n == nil || !ok {
			continue
		}
		p := &out[i]
		p.Detailed = true
		p.Mergeable, p.MergeStateStatus, p.HeadSHA, p.BaseRef = n.Mergeable, n.MergeStateStatus, n.HeadRefOid, n.BaseRefName
		if len(n.Commits.Nodes) > 0 && n.Commits.Nodes[0].Commit.StatusCheckRollup != nil {
			r := n.Commits.Nodes[0].Commit.StatusCheckRollup
			p.ChecksState, p.RequiredChecksState, p.ChecksRunning = r.State, r.required(), r.running()
			p.CheckNames = r.names()
		}
		p.UnresolvedThreads = n.ReviewThreads.unresolved()
		if p.UnresolvedThreads == 0 && n.ReviewThreads.PageInfo.HasNextPage {
			more, err := c.moreUnresolved(ctx, n.ID, n.ReviewThreads)
			if err != nil {
				return err
			}
			p.UnresolvedThreads = more
		}
	}
	return nil
}

// ReviewRequest is an open PR on which login's review is requested.
type ReviewRequest struct {
	ID, Repo, Title, URL, Author string
	Number                       int
	Draft                        bool
	Labels                       []string
	Requester                    string    // who asked (empty if GitHub didn't say)
	RequestedAt                  time.Time // when; zero if no matching timeline event was found
	Team                         string    // "org/slug" when the request was for a team
}

// reviewRequestsQuery takes the Team fragment as %s: reading a team's slug
// needs the read:org scope, so it's only asked for when teams are wanted.
const reviewRequestsQuery = `query($q: String!, $after: String) {
  search(query: $q, type: ISSUE, first: 40, after: $after) {
    pageInfo { hasNextPage endCursor }
    nodes {
      ... on PullRequest {
        id number title url isDraft
        author { login }
        repository { nameWithOwner }
        labels(first: 20) { nodes { name } }
        timelineItems(last: 20, itemTypes: [REVIEW_REQUESTED_EVENT]) {
          nodes {
            ... on ReviewRequestedEvent {
              createdAt
              actor { __typename login }
              requestedReviewer {
                __typename
                ... on User { login }
                %s
              }
            }
          }
        }
      }
    }
  }
}`

// ReviewRequests lists open PRs where login's review is requested: directly
// (user-review-requested), or also through a team (review-requested) when
// teams is true. For each, it finds the latest request that applies, for
// who asked and when.
func (c *Client) ReviewRequests(ctx context.Context, login string, teams bool) ([]ReviewRequest, error) {
	qual := "user-review-requested"
	if teams {
		qual = "review-requested"
	}
	type node struct {
		ID      string `json:"id"`
		Number  int    `json:"number"`
		Title   string `json:"title"`
		URL     string `json:"url"`
		IsDraft bool   `json:"isDraft"`
		Author  *struct {
			Login string `json:"login"`
		} `json:"author"`
		Repository struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
		Labels struct {
			Nodes []struct {
				Name string `json:"name"`
			} `json:"nodes"`
		} `json:"labels"`
		Timeline struct {
			Nodes []struct {
				CreatedAt time.Time `json:"createdAt"`
				Actor     *struct {
					Typename string `json:"__typename"`
					Login    string `json:"login"`
				} `json:"actor"`
				Reviewer *struct {
					Typename     string `json:"__typename"`
					Login        string `json:"login"`
					Slug         string `json:"slug"`
					Organization struct {
						Login string `json:"login"`
					} `json:"organization"`
				} `json:"requestedReviewer"`
			} `json:"nodes"`
		} `json:"timelineItems"`
	}
	var out []ReviewRequest
	vars := map[string]any{"q": fmt.Sprintf("is:pr is:open archived:false %s:%s", qual, login)}
	for page := 0; page < 10; page++ {
		var data struct {
			Search struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []node `json:"nodes"`
			} `json:"search"`
		}
		teamFragment := ""
		if teams {
			teamFragment = "... on Team { slug organization { login } }"
		}
		if err := c.GraphQL(ctx, fmt.Sprintf(reviewRequestsQuery, teamFragment), vars, &data); err != nil {
			return out, err
		}
		for _, n := range data.Search.Nodes {
			if n.ID == "" {
				continue
			}
			rr := ReviewRequest{ID: n.ID, Repo: n.Repository.NameWithOwner, Number: n.Number, Title: n.Title, URL: n.URL, Draft: n.IsDraft}
			if n.Author != nil {
				rr.Author = n.Author.Login
			}
			for _, l := range n.Labels.Nodes {
				rr.Labels = append(rr.Labels, l.Name)
			}
			// The latest request event naming me, or with teams any team
			// request: the search guarantees one of them includes me, but
			// the timeline doesn't say which, so the latest one is shown.
			for _, t := range n.Timeline.Nodes {
				if t.Reviewer == nil {
					continue
				}
				me := t.Reviewer.Typename == "User" && strings.EqualFold(t.Reviewer.Login, login)
				team := teams && t.Reviewer.Typename == "Team"
				if !me && !team || t.CreatedAt.Before(rr.RequestedAt) {
					continue
				}
				rr.RequestedAt, rr.Team, rr.Requester = t.CreatedAt, "", ""
				if team {
					rr.Team = t.Reviewer.Organization.Login + "/" + t.Reviewer.Slug
				}
				if t.Actor != nil {
					rr.Requester = botLogin(t.Actor.Typename, t.Actor.Login)
				}
			}
			out = append(out, rr)
		}
		if !data.Search.PageInfo.HasNextPage {
			break
		}
		vars["after"] = data.Search.PageInfo.EndCursor
	}
	return out, nil
}

// MergedPR is one of login's pull requests that has been merged.
type MergedPR struct {
	ID, Repo, Title, URL, Author string
	Number                       int
	Labels                       []string
	MergedBy                     string // empty if GitHub didn't say
	MergedAt                     time.Time
	// Via is "auto-merge" or "merge queue" when GitHub did the merge later,
	// on behalf of whoever turned it on (who GitHub then credits as
	// MergedBy); empty for a merge someone clicked.
	Via string
}

// Values of MergedPR.Via.
const (
	ViaAutoMerge  = "auto-merge"
	ViaMergeQueue = "merge queue"
)

const mergedQuery = `query($q: String!, $after: String) {
  search(query: $q, type: ISSUE, first: 40, after: $after) {
    pageInfo { hasNextPage endCursor }
    nodes {
      ... on PullRequest {
        id number title url mergedAt
        author { login }
        mergedBy { __typename login }
        repository { nameWithOwner }
        labels(first: 20) { nodes { name } }
        timelineItems(last: 10, itemTypes: [AUTO_MERGE_ENABLED_EVENT, AUTO_MERGE_DISABLED_EVENT, ADDED_TO_MERGE_QUEUE_EVENT, REMOVED_FROM_MERGE_QUEUE_EVENT]) {
          nodes { __typename ... on RemovedFromMergeQueueEvent { reason } }
        }
      }
    }
  }
}`

// mergedVia reads how a PR got merged from its last auto-merge and merge
// queue events: auto-merge still on, or leaving the queue because it merged,
// means GitHub did the merge.
func mergedVia(events []struct {
	Typename string `json:"__typename"`
	Reason   string `json:"reason"`
}) string {
	if len(events) == 0 {
		return ""
	}
	switch last := events[len(events)-1]; last.Typename {
	case "AutoMergeEnabledEvent":
		return ViaAutoMerge
	case "AddedToMergeQueueEvent":
		return ViaMergeQueue
	case "RemovedFromMergeQueueEvent":
		if strings.EqualFold(last.Reason, "merged") {
			return ViaMergeQueue
		}
	}
	return ""
}

// MergedPRs lists login's pull requests merged at or after since (to the
// second; GitHub's search takes a datetime).
func (c *Client) MergedPRs(ctx context.Context, login string, since time.Time) ([]MergedPR, error) {
	type node struct {
		ID       string    `json:"id"`
		Number   int       `json:"number"`
		Title    string    `json:"title"`
		URL      string    `json:"url"`
		MergedAt time.Time `json:"mergedAt"`
		Author   *struct {
			Login string `json:"login"`
		} `json:"author"`
		MergedBy *struct {
			Typename string `json:"__typename"`
			Login    string `json:"login"`
		} `json:"mergedBy"`
		Repository struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
		Labels struct {
			Nodes []struct {
				Name string `json:"name"`
			} `json:"nodes"`
		} `json:"labels"`
		Timeline struct {
			Nodes []struct {
				Typename string `json:"__typename"`
				Reason   string `json:"reason"`
			} `json:"nodes"`
		} `json:"timelineItems"`
	}
	var out []MergedPR
	q := fmt.Sprintf("is:pr is:merged author:%s merged:>=%s", login, since.UTC().Format("2006-01-02T15:04:05Z"))
	vars := map[string]any{"q": q}
	for page := 0; page < 10; page++ {
		var data struct {
			Search struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []node `json:"nodes"`
			} `json:"search"`
		}
		if err := c.GraphQL(ctx, mergedQuery, vars, &data); err != nil {
			return out, err
		}
		for _, n := range data.Search.Nodes {
			if n.ID == "" || n.MergedAt.IsZero() {
				continue
			}
			m := MergedPR{ID: n.ID, Repo: n.Repository.NameWithOwner, Number: n.Number, Title: n.Title, URL: n.URL, MergedAt: n.MergedAt,
				Via: mergedVia(n.Timeline.Nodes)}
			if n.Author != nil {
				m.Author = n.Author.Login
			}
			if n.MergedBy != nil {
				m.MergedBy = botLogin(n.MergedBy.Typename, n.MergedBy.Login)
			}
			for _, l := range n.Labels.Nodes {
				m.Labels = append(m.Labels, l.Name)
			}
			out = append(out, m)
		}
		if !data.Search.PageInfo.HasNextPage {
			break
		}
		vars["after"] = data.Search.PageInfo.EndCursor
	}
	return out, nil
}

// botLogin adds the "[bot]" the REST API uses to a GraphQL Bot login, so
// ignore_authors = ["*[bot]"] matches either way.
func botLogin(typename, login string) string {
	if typename == "Bot" && !strings.HasSuffix(login, "[bot]") {
		return login + "[bot]"
	}
	return login
}

// OnePR is a pull request read by number, for a nudge asked for by hand.
type OnePR struct {
	PR
	State  string // OPEN, CLOSED, MERGED
	Author string // login
}

const onePRQuery = `query($owner: String!, $name: String!, $n: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $n) {
      id number title url isDraft state reviewDecision
      author { login }
      repository { nameWithOwner }
      labels(first: 20) { nodes { name } }
    }
  }
}`

// PullRequest reads one pull request by number. A missing one is a 404
// APIError, so IsNotFound tells it apart.
func (c *Client) PullRequest(ctx context.Context, repo string, n int) (OnePR, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return OnePR{}, fmt.Errorf("%q is not owner/name", repo)
	}
	var data struct {
		Repository *struct {
			PullRequest *struct {
				ID             string `json:"id"`
				Number         int    `json:"number"`
				Title          string `json:"title"`
				URL            string `json:"url"`
				IsDraft        bool   `json:"isDraft"`
				State          string `json:"state"`
				ReviewDecision string `json:"reviewDecision"`
				Author         *struct {
					Login string `json:"login"`
				} `json:"author"`
				Repository struct {
					NameWithOwner string `json:"nameWithOwner"`
				} `json:"repository"`
				Labels struct {
					Nodes []struct {
						Name string `json:"name"`
					} `json:"nodes"`
				} `json:"labels"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	path := fmt.Sprintf("%s#%d", repo, n)
	if err := c.GraphQL(ctx, onePRQuery, map[string]any{"owner": owner, "name": name, "n": n}, &data); err != nil {
		if strings.Contains(err.Error(), "Could not resolve") {
			return OnePR{}, &APIError{Status: 404, Path: path, Message: "Not Found"}
		}
		return OnePR{}, err
	}
	if data.Repository == nil || data.Repository.PullRequest == nil {
		return OnePR{}, &APIError{Status: 404, Path: path, Message: "Not Found"}
	}
	p := data.Repository.PullRequest
	out := OnePR{
		PR: PR{ID: p.ID, Repo: p.Repository.NameWithOwner, Number: p.Number, Title: p.Title, URL: p.URL,
			Draft: p.IsDraft, ReviewDecision: p.ReviewDecision},
		State: p.State,
	}
	if p.Author != nil {
		out.Author = p.Author.Login
	}
	for _, l := range p.Labels.Nodes {
		out.Labels = append(out.Labels, l.Name)
	}
	return out, nil
}
