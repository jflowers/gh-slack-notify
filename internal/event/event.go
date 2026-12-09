// Package event defines the typed GitHub events the notifier reasons about.
package event

import (
	"strconv"
	"strings"
	"time"
)

// Type is the kind of thing that happened, as rules and config name it.
type Type string

const (
	Mention          Type = "mention"
	Comment          Type = "comment"
	ChangesRequested Type = "changes_requested"
	Approved         Type = "approved"
	ReadyToMerge     Type = "ready_to_merge"
	ReviewRequested  Type = "review_requested"
	Merged           Type = "merged"
	NeedsMaintainer  Type = "needs_maintainer"
)

// AllTypes lists every event type in priority order (highest first). The
// order only matters among the types one comment or review can produce;
// ready_to_merge, review_requested and merged come from their own sources.
var AllTypes = []Type{Mention, ChangesRequested, Approved, Comment, ReadyToMerge, ReviewRequested, Merged}

// OptInTypes are valid but never on by default: needs_maintainer pings other
// people in a channel, so it is only sent where config names it.
var OptInTypes = []Type{NeedsMaintainer}

// Valid reports whether t is a known event type.
func Valid(t Type) bool {
	for _, a := range AllTypes {
		if a == t {
			return true
		}
	}
	for _, a := range OptInTypes {
		if a == t {
			return true
		}
	}
	return false
}

// Kind is the type of thread an event happened on.
type Kind string

const (
	Issue Kind = "issue"
	PR    Kind = "pr"
)

// Event is one notifiable occurrence. One GitHub source object (a comment, a
// review, a PR's transition to ready) yields at most one Event.
type Event struct {
	ID   string // stable dedupe key, e.g. "comment:123", "review:456"
	Type Type

	Repo   string // owner/name
	Number int
	Kind   Kind
	Title  string
	URL    string // html URL, anchored to the comment/review when there is one

	ThreadAuthor string
	Labels       []string
	Draft        bool

	Actor       string // login that caused it; empty for ready_to_merge (and a merge GitHub has no merger for)
	Body        string // comment/review text, raw markdown
	ReviewState string // APPROVED, CHANGES_REQUESTED, COMMENTED for review-sourced events
	InlineCount int    // inline comments attached to a review
	Team        string // review_requested via a team: "org/slug"
	MergedVia   string // merged: "auto-merge" or "merge queue" when GitHub merged it later
	Ping        string // needs_maintainer: Slack mention markup for who to ask, from config
	AuthorPing  string // needs_maintainer: Slack mention markup for me, from config
	Summary     string // needs_maintainer: a short AI summary of the PR, plain text
	Summarized  bool   // needs_maintainer: a summary was tried (Summary may still be empty)
	At          time.Time
}

// Owner returns the org/user part of Repo.
func (e Event) Owner() string {
	owner, _, _ := strings.Cut(e.Repo, "/")
	return owner
}

// Ref returns "owner/name#N".
func (e Event) Ref() string {
	return e.Repo + "#" + strconv.Itoa(e.Number)
}

// Verb describes what happened, for messages: "commented", "approved", ….
func (e Event) Verb() string {
	switch {
	case e.Type == ReadyToMerge:
		return "is ready to merge"
	case e.Type == NeedsMaintainer:
		return "needs a maintainer's approval"
	case e.Type == ReviewRequested:
		return "requested your review on"
	case e.Type == Merged:
		return "merged"
	case e.ReviewState == "APPROVED":
		return "approved"
	case e.ReviewState == "CHANGES_REQUESTED":
		return "requested changes on"
	case e.ReviewState == "COMMENTED":
		return "reviewed"
	case e.Type == Mention:
		return "mentioned you on"
	default:
		return "commented on"
	}
}
