package classify

import (
	"fmt"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/github"
)

// Readiness is a PR's merge readiness at one poll.
type Readiness int

const (
	Unknown  Readiness = iota // GitHub is still computing; treat as "no change"
	NotReady                  // something blocks the merge
	Ready
)

// ReadyRules are the extra ready_to_merge requirements from config.
type ReadyRules struct {
	RequireApproval bool
	RequireChecks   bool
}

// approved reports whether the PR counts as approved. reviewDecision is only
// set when branch protection requires reviews; without it, fall back to the
// latest opinionated reviews: at least one approval and no change requests.
func approved(pr github.PR) bool {
	switch pr.ReviewDecision {
	case "APPROVED":
		return true
	case "":
		return pr.Approvals > 0 && pr.ChangesReqs == 0
	}
	return false
}

// NeedsDetail reports whether pr could be ready, so its (slow) merge details
// are worth fetching.
func NeedsDetail(pr github.PR, r ReadyRules) bool {
	return !pr.Draft && (!r.RequireApproval || approved(pr))
}

// Assess decides whether pr is ready to merge. GitHub's mergeStateStatus
// CLEAN already folds in branch protection; the rules add requirements for
// repos without it.
func Assess(pr github.PR, r ReadyRules) (Readiness, string) {
	switch {
	case pr.Draft:
		return NotReady, "draft"
	case r.RequireApproval && !approved(pr):
		return NotReady, fmt.Sprintf("not approved (reviewDecision=%s, %d approval(s), %d change request(s))",
			orNone(pr.ReviewDecision), pr.Approvals, pr.ChangesReqs)
	case !pr.Detailed:
		return Unknown, "merge details not fetched"
	case pr.Mergeable == "UNKNOWN" || pr.MergeStateStatus == "UNKNOWN" || pr.Mergeable == "":
		return Unknown, "GitHub is still computing mergeability"
	case pr.Mergeable != "MERGEABLE":
		return NotReady, "mergeable=" + pr.Mergeable
	case pr.MergeStateStatus != "CLEAN":
		return NotReady, "mergeStateStatus=" + pr.MergeStateStatus
	case r.RequireChecks && pr.ChecksState != "" && pr.ChecksState != "SUCCESS":
		return NotReady, "checks " + pr.ChecksState
	}
	return Ready, "ready"
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// ReadyEvent builds the ready_to_merge event for pr at time at.
func ReadyEvent(pr github.PR, author string, at time.Time) event.Event {
	return event.Event{
		ID:   fmt.Sprintf("ready:%s:%d", pr.ID, at.Unix()),
		Type: event.ReadyToMerge, Kind: event.PR,
		Repo: pr.Repo, Number: pr.Number, Title: pr.Title, URL: pr.URL,
		ThreadAuthor: author, Labels: pr.Labels, Draft: pr.Draft, At: at,
	}
}

// ReviewRequestEvent is the review_requested event for rr, first seen as
// requested at at. The ID includes the request time, so a re-request after
// you've reviewed fires again.
func ReviewRequestEvent(rr github.ReviewRequest, at time.Time) event.Event {
	return event.Event{
		ID:   fmt.Sprintf("review_requested:%s:%d", rr.ID, at.Unix()),
		Type: event.ReviewRequested, Kind: event.PR,
		Repo: rr.Repo, Number: rr.Number, Title: rr.Title, URL: rr.URL,
		ThreadAuthor: rr.Author, Labels: rr.Labels, Draft: rr.Draft,
		Actor: rr.Requester, Team: rr.Team, At: at,
	}
}

// MergedEvent is the merged event for one of the user's PRs. A PR merges
// once, so its node ID is the whole key.
func MergedEvent(m github.MergedPR) event.Event {
	return event.Event{
		ID:   "merged:" + m.ID,
		Type: event.Merged, Kind: event.PR,
		Repo: m.Repo, Number: m.Number, Title: m.Title, URL: m.URL,
		ThreadAuthor: m.Author, Labels: m.Labels,
		Actor: m.MergedBy, MergedVia: m.Via, At: m.MergedAt,
	}
}
