// Package classify turns GitHub activity into typed notifier events.
package classify

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/event"
	"github.com/jflowers/gh-slack-notify/internal/github"
)

// API is the subset of the GitHub client the classifier reads.
type API interface {
	Issue(ctx context.Context, repo string, n int) (github.Issue, error)
	IssueComments(ctx context.Context, repo string, n int, since time.Time) ([]github.Comment, error)
	Reviews(ctx context.Context, repo string, n int) ([]github.Review, error)
	ReviewComments(ctx context.Context, repo string, n int, since time.Time) ([]github.Comment, error)
}

// Classifier knows who "me" is.
type Classifier struct {
	User       string // GitHub login of the person being notified
	IgnoreSelf bool
}

func (c Classifier) isSelf(login string) bool {
	return c.IgnoreSelf && strings.EqualFold(login, c.User)
}

// Thread returns the events created on repo#n at or after since, oldest
// first. Each comment or review yields at most one event, typed by priority:
// mention > changes_requested > approved > comment.
func (c Classifier) Thread(ctx context.Context, api API, repo string, n int, since time.Time) ([]event.Event, error) {
	iss, err := api.Issue(ctx, repo, n)
	if err != nil {
		return nil, err
	}
	mine := strings.EqualFold(iss.User.Login, c.User)
	base := event.Event{
		Repo: repo, Number: n, Title: iss.Title, URL: iss.HTMLURL,
		ThreadAuthor: iss.User.Login, Labels: iss.LabelNames(), Draft: iss.Draft, Kind: event.Issue,
	}
	if iss.IsPR() {
		base.Kind = event.PR
	}
	var out []event.Event
	add := func(e event.Event) { out = append(out, e) }

	// The opening post, when it is new and mentions me.
	if !iss.CreatedAt.Before(since) && !c.isSelf(iss.User.Login) && Mentions(iss.Body, c.User) {
		e := base
		e.ID, e.Type, e.Actor, e.Body, e.At = fmt.Sprintf("issue:%d", iss.ID), event.Mention, iss.User.Login, iss.Body, iss.CreatedAt
		add(e)
	}

	comments, err := api.IssueComments(ctx, repo, n, since)
	if err != nil {
		return nil, err
	}
	for _, cm := range comments {
		if cm.CreatedAt.Before(since) || c.isSelf(cm.User.Login) {
			continue // edited old comment, or my own
		}
		if t, ok := c.commentType(cm.Body, mine); ok {
			e := base
			e.ID, e.Type, e.Actor, e.Body, e.URL, e.At = fmt.Sprintf("comment:%d", cm.ID), t, cm.User.Login, cm.Body, cm.HTMLURL, cm.CreatedAt
			add(e)
		}
	}

	if base.Kind == event.PR {
		evs, err := c.reviews(ctx, api, base, mine, since)
		if err != nil {
			return nil, err
		}
		out = append(out, evs...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

func (c Classifier) commentType(body string, mine bool) (event.Type, bool) {
	switch {
	case Mentions(body, c.User):
		return event.Mention, true
	case mine:
		return event.Comment, true
	}
	return "", false
}

func (c Classifier) reviews(ctx context.Context, api API, base event.Event, mine bool, since time.Time) ([]event.Event, error) {
	reviews, err := api.Reviews(ctx, base.Repo, base.Number)
	if err != nil {
		return nil, err
	}
	inline, err := api.ReviewComments(ctx, base.Repo, base.Number, since)
	if err != nil {
		return nil, err
	}
	byReview := map[int64][]github.Comment{}
	for _, cm := range inline {
		if !cm.CreatedAt.Before(since) {
			byReview[cm.ReviewID] = append(byReview[cm.ReviewID], cm)
		}
	}

	var out []event.Event
	claimed := map[int64]bool{}
	for _, r := range reviews {
		if r.SubmittedAt.Before(since) {
			continue
		}
		// Claim the review's inline comments even when the review itself is
		// skipped, so a dismissed review doesn't resurface as loose comments.
		claimed[r.ID] = true
		if r.State == "PENDING" || r.State == "DISMISSED" || c.isSelf(r.User.Login) {
			continue
		}
		cms := byReview[r.ID]
		text := r.Body
		for _, cm := range cms {
			text += "\n" + cm.Body
		}
		var t event.Type
		switch {
		case Mentions(text, c.User):
			t = event.Mention
		case !mine:
			continue
		case r.State == "CHANGES_REQUESTED":
			t = event.ChangesRequested
		case r.State == "APPROVED":
			t = event.Approved
		case strings.TrimSpace(r.Body) == "" && len(cms) == 0:
			continue // empty "comment" review, nothing to say
		default:
			t = event.Comment
		}
		e := base
		e.ID, e.Type, e.Actor, e.ReviewState, e.InlineCount, e.At = fmt.Sprintf("review:%d", r.ID), t, r.User.Login, r.State, len(cms), r.SubmittedAt
		e.Body, e.URL = r.Body, r.HTMLURL
		if strings.TrimSpace(e.Body) == "" && len(cms) > 0 {
			e.Body, e.URL = cms[0].Body, cms[0].HTMLURL
		}
		out = append(out, e)
	}

	// Inline comments whose review isn't in the window (rare): treat each as a comment.
	for id, cms := range byReview {
		if claimed[id] {
			continue
		}
		for _, cm := range cms {
			if c.isSelf(cm.User.Login) {
				continue
			}
			if t, ok := c.commentType(cm.Body, mine); ok {
				e := base
				e.ID, e.Type, e.Actor, e.Body, e.URL, e.At = fmt.Sprintf("review_comment:%d", cm.ID), t, cm.User.Login, cm.Body, cm.HTMLURL, cm.CreatedAt
				out = append(out, e)
			}
		}
	}
	return out, nil
}
