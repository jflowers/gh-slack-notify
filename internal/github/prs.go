package github

import (
	"context"
	"fmt"
)

// PR is one of the user's open pull requests with its merge readiness.
//
// Fetching mergeability is slow (GitHub computes it per PR), so MyOpenPRs
// fetches it only for PRs the caller asks about; the rest have Detailed=false
// and empty Mergeable/MergeStateStatus/ChecksState/HeadSHA.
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
	HeadSHA          string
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

const prDetailQuery = `query($ids: [ID!]!) {
  nodes(ids: $ids) {
    ... on PullRequest {
      id mergeable mergeStateStatus headRefOid
      commits(last: 1) { nodes { commit { statusCheckRollup { state } } } }
    }
  }
}`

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

func (c *Client) prDetails(ctx context.Context, ids []string, out []PR, idx map[string]int) error {
	var data struct {
		Nodes []struct {
			ID               string `json:"id"`
			Mergeable        string `json:"mergeable"`
			MergeStateStatus string `json:"mergeStateStatus"`
			HeadRefOid       string `json:"headRefOid"`
			Commits          struct {
				Nodes []struct {
					Commit struct {
						StatusCheckRollup *struct {
							State string `json:"state"`
						} `json:"statusCheckRollup"`
					} `json:"commit"`
				} `json:"nodes"`
			} `json:"commits"`
		} `json:"nodes"`
	}
	if err := c.GraphQL(ctx, prDetailQuery, map[string]any{"ids": ids}, &data); err != nil {
		return err
	}
	for _, n := range data.Nodes {
		i, ok := idx[n.ID]
		if !ok {
			continue
		}
		p := &out[i]
		p.Detailed = true
		p.Mergeable, p.MergeStateStatus, p.HeadSHA = n.Mergeable, n.MergeStateStatus, n.HeadRefOid
		if len(n.Commits.Nodes) > 0 && n.Commits.Nodes[0].Commit.StatusCheckRollup != nil {
			p.ChecksState = n.Commits.Nodes[0].Commit.StatusCheckRollup.State
		}
	}
	return nil
}
