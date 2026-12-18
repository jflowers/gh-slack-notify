package state

import (
	"context"
	"time"
)

// Outcomes a struck nudge can show, and one that edits nothing.
const (
	StrikeMerged = "merged"
	StrikeClosed = "closed"
	StrikeGone   = "gone" // the PR can't be read any more: leave the message be
)

// strikable picks the nudge deliveries a strike can edit: ones that
// landed with a ts, through a bot token (webhook posts can't be edited).
const strikable = `dl.ts != '' AND dl.error = '' AND dl.route NOT LIKE 'webhook:%'`

// UnstruckNudgeRefs returns the refs of PRs with nudges that could still
// be struck through, for checking whether those PRs are settled.
func (t *Tx) UnstruckNudgeRefs() ([]string, error) {
	rows, err := t.tx.Query(`SELECT DISTINCT e.ref FROM events e JOIN deliveries dl ON dl.event_id = e.id
		WHERE e.type = 'needs_maintainer' AND dl.strike = '' AND ` + strikable + ` ORDER BY e.ref`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkStrike settles ref's nudges with outcome; the flush edits them.
func (t *Tx) MarkStrike(ref, outcome string) error {
	_, err := t.tx.Exec(`UPDATE deliveries AS dl SET strike = ? WHERE dl.strike = '' AND `+strikable+`
		AND dl.event_id IN (SELECT id FROM events WHERE type = 'needs_maintainer' AND ref = ? COLLATE NOCASE)`, outcome, ref)
	return err
}

// Strike is a posted nudge waiting to be struck through.
type Strike struct {
	EventID, Route, Channel, TS string
	Outcome                     string
	Payload                     []byte // the nudge as it was sent
}

// PendingStrikes returns the nudges marked for striking but not yet edited.
func (d *DB) PendingStrikes(ctx context.Context) ([]Strike, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT dl.event_id, dl.route, dl.channel, dl.ts, dl.strike, e.payload
		FROM deliveries dl JOIN events e ON e.id = dl.event_id
		WHERE dl.strike != '' AND dl.struck_at = '' ORDER BY dl.at, dl.rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Strike
	for rows.Next() {
		var s Strike
		var payload string
		if err := rows.Scan(&s.EventID, &s.Route, &s.Channel, &s.TS, &s.Outcome, &payload); err != nil {
			return nil, err
		}
		s.Payload = []byte(payload)
		out = append(out, s)
	}
	return out, rows.Err()
}

// Struck records that a nudge was edited, or, with failure set, that it
// won't be.
func (d *DB) Struck(ctx context.Context, eventID, route, failure string, now time.Time) error {
	_, err := d.db.ExecContext(ctx, `UPDATE deliveries SET struck_at = ?, strike_error = ? WHERE event_id = ? AND route = ?`,
		fmtTime(now), failure, eventID, route)
	return err
}
