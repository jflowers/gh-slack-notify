package state

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The states of a nudge asked for by hand. A request starts open; the
// daemon either queues its nudge in the outbox or fails it. NudgeRequest
// reports a queued one as sent once Slack took it, or failed if the
// outbox gave up.
const (
	ReqOpen   = "open"
	ReqQueued = "queued"
	ReqSent   = "sent"
	ReqFailed = "failed"
)

// NudgeRequest is a nudge asked for by hand (gh-slack-notify nudge). The
// command has no tokens (on a server they are the service's alone), so it
// leaves the request here and the daemon sends the nudge.
type NudgeRequest struct {
	ID          int64
	Ref         string // owner/name#N
	RequestedAt time.Time
	State       string
	EventID     string // the outbox event, once queued
	Error       string // why it failed, or the last delivery error while queued
	DoneAt      time.Time
	SentAt      time.Time // when Slack took it (ReqSent)
	Routes      []string  // where it was sent (ReqSent)
}

// AddNudgeRequest asks the daemon to nudge the maintainers about ref. An
// open request for the same PR is reused rather than doubled.
func (d *DB) AddNudgeRequest(ctx context.Context, ref string, now time.Time) (int64, error) {
	var id int64
	err := d.db.QueryRowContext(ctx, `SELECT id FROM nudge_requests WHERE ref = ? COLLATE NOCASE AND state = ? ORDER BY id LIMIT 1`,
		ref, ReqOpen).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	res, err := d.db.ExecContext(ctx, `INSERT INTO nudge_requests(ref, requested_at, state) VALUES(?, ?, ?)`, ref, fmtTime(now), ReqOpen)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// OpenNudgeRequests returns the requests the daemon hasn't handled, oldest
// first.
func (d *DB) OpenNudgeRequests(ctx context.Context) ([]NudgeRequest, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id, ref, requested_at FROM nudge_requests WHERE state = ? ORDER BY id`, ReqOpen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NudgeRequest
	for rows.Next() {
		r := NudgeRequest{State: ReqOpen}
		var at string
		if err := rows.Scan(&r.ID, &r.Ref, &at); err != nil {
			return nil, err
		}
		r.RequestedAt, _ = parseTime(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// FailNudgeRequest closes a request that won't be sent.
func (d *DB) FailNudgeRequest(ctx context.Context, id int64, why string, now time.Time) error {
	_, err := d.db.ExecContext(ctx, `UPDATE nudge_requests SET state = ?, error = ?, done_at = ? WHERE id = ?`,
		ReqFailed, why, fmtTime(now), id)
	return err
}

// QueueNudgeRequest records, in the transaction that put the nudge in
// the outbox, that request id became eventID.
func (t *Tx) QueueNudgeRequest(id int64, eventID string, now time.Time) error {
	_, err := t.tx.Exec(`UPDATE nudge_requests SET state = ?, event_id = ?, done_at = ? WHERE id = ?`,
		ReqQueued, eventID, fmtTime(now), id)
	return err
}

// NudgeRequest returns one request. A queued one reads as sent once a
// route took it, and as failed once the outbox let it go undelivered.
func (d *DB) NudgeRequest(ctx context.Context, id int64) (NudgeRequest, error) {
	r := NudgeRequest{ID: id}
	var at, done string
	err := d.db.QueryRowContext(ctx, `SELECT ref, requested_at, state, event_id, error, done_at FROM nudge_requests WHERE id = ?`, id).
		Scan(&r.Ref, &at, &r.State, &r.EventID, &r.Error, &done)
	if err != nil {
		return r, err
	}
	r.RequestedAt, _ = parseTime(at)
	if done != "" {
		r.DoneAt, _ = parseTime(done)
	}
	if r.State != ReqQueued || r.EventID == "" {
		return r, nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT route, at FROM deliveries WHERE event_id = ? AND error = '' ORDER BY at`, r.EventID)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var route, at string
		if err := rows.Scan(&route, &at); err != nil {
			rows.Close()
			return r, err
		}
		r.Routes = append(r.Routes, route)
		if r.SentAt.IsZero() {
			r.SentAt, _ = parseTime(at)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return r, err
	}
	if len(r.Routes) > 0 {
		r.State = ReqSent
		return r, nil
	}
	var pending int
	var lastErr string
	err = d.db.QueryRowContext(ctx, `SELECT pending, last_error FROM events WHERE id = ?`, r.EventID).Scan(&pending, &lastErr)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	r.Error = lastErr
	if pending == 0 {
		r.State = ReqFailed
		if r.Error == "" {
			r.Error = "no route took it"
		}
	}
	return r, nil
}

// NudgeHistory is what the state knows about one PR's nudges.
type NudgeHistory struct {
	// Last is when a nudge about the PR last reached a route, within the
	// events kept (Retention); zero if none.
	Last       time.Time
	LastRoutes []string
	LastByHand bool // asked for with gh-slack-notify nudge
	// Count is how many nudges reached a route within the events kept.
	Count int
	// Requested: a nudge asked for by hand the daemon hasn't picked up.
	Requested bool
	// Queued: a nudge waits in the outbox (Slack failing); QueuedError is
	// the last delivery error.
	Queued      bool
	QueuedError string
	// Clock is when the automatic reminder last reset (the last nudge, or
	// when the PR was first seen waiting); zero when not tracked.
	Clock time.Time
}

// NudgeHistory returns ref's nudges.
func (d *DB) NudgeHistory(ctx context.Context, ref string) (NudgeHistory, error) {
	var h NudgeHistory
	rows, err := d.db.QueryContext(ctx, `SELECT e.id, dl.route, dl.at,
		EXISTS(SELECT 1 FROM nudge_requests r WHERE r.event_id = e.id)
		FROM events e JOIN deliveries dl ON dl.event_id = e.id
		WHERE e.type = 'needs_maintainer' AND e.ref = ? COLLATE NOCASE AND dl.error = ''
		ORDER BY dl.at DESC, dl.rowid DESC`, ref)
	if err != nil {
		return h, err
	}
	seen := map[string]bool{}
	lastID := ""
	for rows.Next() {
		var id, route, at string
		var byHand bool
		if err := rows.Scan(&id, &route, &at, &byHand); err != nil {
			rows.Close()
			return h, err
		}
		if !seen[id] {
			seen[id] = true
			h.Count++
		}
		if lastID == "" {
			lastID = id
			h.Last, _ = parseTime(at)
			h.LastByHand = byHand
		}
		if id == lastID {
			h.LastRoutes = append(h.LastRoutes, route)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return h, err
	}
	var n int
	if err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM nudge_requests WHERE ref = ? COLLATE NOCASE AND state = ?`,
		ref, ReqOpen).Scan(&n); err != nil {
		return h, err
	}
	h.Requested = n > 0
	err = d.db.QueryRowContext(ctx, `SELECT last_error FROM events WHERE type = 'needs_maintainer' AND ref = ? COLLATE NOCASE
		AND pending = 1 ORDER BY at DESC LIMIT 1`, ref).Scan(&h.QueuedError)
	switch {
	case err == nil:
		h.Queued = true
	case !errors.Is(err, sql.ErrNoRows):
		return h, err
	}
	var clock string
	err = d.db.QueryRowContext(ctx, `SELECT nudged_at FROM pr_nudges WHERE ref = ? COLLATE NOCASE ORDER BY nudged_at DESC LIMIT 1`, ref).Scan(&clock)
	switch {
	case err == nil:
		h.Clock, _ = parseTime(clock)
	case !errors.Is(err, sql.ErrNoRows):
		return h, err
	}
	return h, nil
}
