package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// migrations bring an older database up to date. Index i moves the schema
// from user_version i to i+1; the base schema above is version 0.
var migrations = []string{
	// 1: the outbox. Events that should be sent carry their payload and stay
	// pending until every route has a delivery row.
	`ALTER TABLE events ADD COLUMN payload TEXT NOT NULL DEFAULT '';
	 ALTER TABLE events ADD COLUMN pending INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE events ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE events ADD COLUMN last_error TEXT NOT NULL DEFAULT '';
	 ALTER TABLE events ADD COLUMN next_try TEXT NOT NULL DEFAULT '';
	 CREATE INDEX IF NOT EXISTS events_pending ON events(pending, next_try);
	 CREATE TABLE IF NOT EXISTS deliveries (
	   event_id TEXT NOT NULL,
	   route    TEXT NOT NULL,        -- as configured: dm, #name or a channel ID
	   channel  TEXT NOT NULL,        -- Slack channel ID it landed in ('' if it failed for good)
	   ts       TEXT NOT NULL,        -- Slack message ts, for threading later
	   error    TEXT NOT NULL DEFAULT '',
	   at       TEXT NOT NULL,
	   PRIMARY KEY (event_id, route)
	 );`,
	// 2: digests. Events held by quiet hours are sent together as one
	// summary per route; their delivery rows share the digest's ts.
	`ALTER TABLE events ADD COLUMN digest INTEGER NOT NULL DEFAULT 0;`,
	// 3: open review requests, to notify once when one appears.
	`CREATE TABLE IF NOT EXISTS review_requests (
	   node_id      TEXT PRIMARY KEY,
	   ref          TEXT NOT NULL,
	   requested_at TEXT NOT NULL,
	   seen_at      TEXT NOT NULL
	 );`,
	// 4: when each of my open PRs last nudged the maintainers.
	`CREATE TABLE IF NOT EXISTS pr_nudges (
	   node_id   TEXT PRIMARY KEY,
	   ref       TEXT NOT NULL,
	   nudged_at TEXT NOT NULL,
	   seen_at   TEXT NOT NULL
	 );`,
	// 5: nudges asked for by hand (gh-slack-notify nudge), for the daemon
	// to send. state: open (waiting for the daemon), queued (in the
	// outbox as event_id), failed (error says why).
	`CREATE TABLE IF NOT EXISTS nudge_requests (
	   id           INTEGER PRIMARY KEY AUTOINCREMENT,
	   ref          TEXT NOT NULL,
	   requested_at TEXT NOT NULL,
	   state        TEXT NOT NULL DEFAULT 'open',
	   event_id     TEXT NOT NULL DEFAULT '',
	   error        TEXT NOT NULL DEFAULT '',
	   done_at      TEXT NOT NULL DEFAULT ''
	 );
	 CREATE INDEX IF NOT EXISTS nudge_requests_state ON nudge_requests(state);`,
	// 6: striking through a nudge once its PR is merged or closed. strike
	// is the outcome to show ('' until the PR is settled); struck_at is
	// when the message was edited, or given up on (strike_error says why).
	`ALTER TABLE deliveries ADD COLUMN strike TEXT NOT NULL DEFAULT '';
	 ALTER TABLE deliveries ADD COLUMN struck_at TEXT NOT NULL DEFAULT '';
	 ALTER TABLE deliveries ADD COLUMN strike_error TEXT NOT NULL DEFAULT '';`,
}

func migrate(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	for ; v < len(migrations); v++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[v]); err != nil {
			tx.Rollback()
			return fmt.Errorf("to version %d: %w", v+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Queued is an outbox entry: an event still owed to one or more routes.
type Queued struct {
	ID       string
	Payload  []byte
	Routes   []string // routes not yet delivered
	Attempts int
	At       time.Time // when it was recorded
	Digest   bool      // held by quiet hours; send in a summary
}

// Pending returns outbox entries due at now, oldest first. These calls run
// outside a cycle's transaction, each committing on its own, so a crash
// mid-delivery loses at most the record of one message.
func (d *DB) Pending(ctx context.Context, now time.Time) ([]Queued, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id, payload, route, attempts, at, digest FROM events
		WHERE pending = 1 AND next_try <= ? ORDER BY at, id`, fmtTime(now))
	if err != nil {
		return nil, err
	}
	var out []Queued
	for rows.Next() {
		var q Queued
		var payload, route, at string
		if err := rows.Scan(&q.ID, &payload, &route, &q.Attempts, &at, &q.Digest); err != nil {
			rows.Close()
			return nil, err
		}
		q.Payload = []byte(payload)
		q.At, _ = parseTime(at)
		for _, r := range strings.Split(route, ",") {
			if r = strings.TrimSpace(r); r != "" {
				q.Routes = append(q.Routes, r)
			}
		}
		out = append(out, q)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		done, err := d.delivered(ctx, out[i].ID)
		if err != nil {
			return nil, err
		}
		var left []string
		for _, r := range out[i].Routes {
			if !done[r] {
				left = append(left, r)
			}
		}
		out[i].Routes = left
	}
	return out, nil
}

func (d *DB) delivered(ctx context.Context, id string) (map[string]bool, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT route FROM deliveries WHERE event_id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	done := map[string]bool{}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		done[r] = true
	}
	return done, rows.Err()
}

// Delivered records that id reached route. failure is non-empty when the
// route failed for good (e.g. channel_not_found) and must not be retried.
func (d *DB) Delivered(ctx context.Context, id, route, channel, ts, failure string, now time.Time) error {
	_, err := d.db.ExecContext(ctx, `INSERT OR REPLACE INTO deliveries(event_id, route, channel, ts, error, at) VALUES(?, ?, ?, ?, ?, ?)`,
		id, route, channel, ts, failure, fmtTime(now))
	return err
}

// SetPayload replaces id's outbox payload, e.g. with a summary added, so
// a retry sends what the first attempt would have.
func (d *DB) SetPayload(ctx context.Context, id string, payload []byte) error {
	_, err := d.db.ExecContext(ctx, `UPDATE events SET payload = ? WHERE id = ?`, string(payload), id)
	return err
}

// Done takes id out of the outbox.
func (d *DB) Done(ctx context.Context, id, lastErr string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE events SET pending = 0, last_error = ? WHERE id = ?`, lastErr, id)
	return err
}

// Retry leaves id in the outbox and schedules the next attempt.
func (d *DB) Retry(ctx context.Context, id, lastErr string, next time.Time) error {
	_, err := d.db.ExecContext(ctx, `UPDATE events SET attempts = attempts + 1, last_error = ?, next_try = ? WHERE id = ?`,
		lastErr, fmtTime(next), id)
	return err
}

// ThreadRoot returns where the first message about ref went on route, for
// replying in its thread. Digests never start threads. Empty if none.
func (d *DB) ThreadRoot(ctx context.Context, ref, route string) (channel, ts string, err error) {
	err = d.db.QueryRowContext(ctx, `SELECT dl.channel, dl.ts FROM deliveries dl JOIN events e ON e.id = dl.event_id
		WHERE e.ref = ? AND dl.route = ? AND dl.ts != '' AND e.digest = 0
		ORDER BY dl.at, dl.rowid LIMIT 1`, ref, route).Scan(&channel, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return channel, ts, err
}

// Held counts digest events waiting for their quiet hours to end.
func (d *DB) Held(ctx context.Context) (int, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE pending = 1 AND digest = 1`).Scan(&n)
	return n, err
}

// Backlog counts outbox entries, due or not.
func (d *DB) Backlog(ctx context.Context) (int, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE pending = 1`).Scan(&n)
	return n, err
}
