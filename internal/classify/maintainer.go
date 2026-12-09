package classify

import (
	"fmt"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/github"
)

// MaybeAwaitingMaintainer reports whether pr could be waiting only on a
// maintainer's approval, so its merge details are worth fetching.
func MaybeAwaitingMaintainer(pr github.PR) bool {
	return !pr.Draft && !approved(pr) && pr.ChangesReqs == 0 && pr.ReviewDecision != "CHANGES_REQUESTED"
}

// AwaitingMaintainer decides whether the only thing between pr and a merge
// is an approval: not a draft, no change requests, no unresolved review
// threads (some repos require them resolved, and an open question means
// it's not the maintainers' move yet), no conflicts, required checks
// green (or none required: checks the repo doesn't require can fail
// without holding up a merge), and either branch protection blocking it for a required
// review, or (without required reviews) no approval yet while the
// ready_to_merge rules ask for one.
func AwaitingMaintainer(pr github.PR, r ReadyRules) (Readiness, string) {
	switch {
	case pr.Draft:
		return NotReady, "draft"
	case approved(pr):
		return NotReady, "already approved"
	case pr.ChangesReqs > 0 || pr.ReviewDecision == "CHANGES_REQUESTED":
		return NotReady, "changes requested"
	case !pr.Detailed:
		return Unknown, "merge details not fetched"
	case pr.Mergeable == "UNKNOWN" || pr.MergeStateStatus == "UNKNOWN" || pr.Mergeable == "":
		return Unknown, "GitHub is still computing mergeability"
	case pr.Mergeable != "MERGEABLE":
		return NotReady, "mergeable=" + pr.Mergeable
	case pr.RequiredChecksState != "" && pr.RequiredChecksState != "SUCCESS":
		return NotReady, "required checks " + pr.RequiredChecksState
	case pr.UnresolvedThreads > 0:
		return NotReady, fmt.Sprintf("%d unresolved review thread(s)", pr.UnresolvedThreads)
	case pr.ReviewDecision == "REVIEW_REQUIRED" && pr.MergeStateStatus == "BLOCKED":
		return Ready, "blocked only on a required review"
	case pr.ReviewDecision == "" && r.RequireApproval && pr.MergeStateStatus == "CLEAN":
		return Ready, "clean, waiting on an approval"
	}
	return NotReady, fmt.Sprintf("mergeStateStatus=%s, reviewDecision=%s", pr.MergeStateStatus, orNone(pr.ReviewDecision))
}

// NeedsMaintainerEvent is the needs_maintainer nudge for pr at time at. The
// ID carries the time, so a reminder later is a new event.
func NeedsMaintainerEvent(pr github.PR, author, ping, authorPing string, at time.Time) event.Event {
	return event.Event{
		ID:   fmt.Sprintf("needs_maintainer:%s:%d", pr.ID, at.Unix()),
		Type: event.NeedsMaintainer, Kind: event.PR,
		Repo: pr.Repo, Number: pr.Number, Title: pr.Title, URL: pr.URL,
		ThreadAuthor: author, Labels: pr.Labels, Draft: pr.Draft, Ping: ping, AuthorPing: authorPing, At: at,
	}
}
