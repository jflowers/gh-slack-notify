// Package state persists watermarks, dedupe records and PR readiness in SQLite.
package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS kv (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS threads (
  key   TEXT PRIMARY KEY,           -- owner/name#N
  since TEXT NOT NULL               -- RFC3339; events before this are already handled
);
CREATE TABLE IF NOT EXISTS events (
  id       TEXT PRIMARY KEY,        -- event.Event.ID
  type     TEXT NOT NULL,
  ref      TEXT NOT NULL,
  notified INTEGER NOT NULL,        -- 1 if a notification was sent
  route    TEXT NOT NULL DEFAULT '',
  at       TEXT NOT NULL            -- when it was handled
);
CREATE TABLE IF NOT EXISTS pr_ready (
  node_id    TEXT PRIMARY KEY,
  ref        TEXT NOT NULL,
  ready      INTEGER NOT NULL,
  head_sha   TEXT NOT NULL,
  changed_at TEXT NOT NULL,
  seen_at    TEXT NOT NULL
);
`

// DB is the state database.
type DB struct{ db *sql.DB }

// DefaultPath is $STATE_DIRECTORY/state.db under systemd, else
// ~/.local/state/gh-slack-notify/state.db.
func DefaultPath() string {
	if d := os.Getenv("STATE_DIRECTORY"); d != "" {
		return filepath.Join(d, "state.db")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "gh-slack-notify", "state.db")
}

// Open opens (creating if needed) the database at path.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("state: init schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("state: migrate: %w", err)
	}
	return &DB{db: db}, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.db.Close() }

// Tx is one poll cycle's view of state. Commit makes it durable; Rollback
// (used by --dry-run) discards everything the cycle wrote.
type Tx struct{ tx *sql.Tx }

// Begin starts a transaction.
func (d *DB) Begin(ctx context.Context) (*Tx, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return &Tx{tx: tx}, nil
}

func (t *Tx) Commit() error   { return t.tx.Commit() }
func (t *Tx) Rollback() error { return t.tx.Rollback() }

func fmtTime(tm time.Time) string { return tm.UTC().Format(time.RFC3339Nano) }

func parseTime(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) }

// Get returns a kv value ("" if unset).
func (t *Tx) Get(key string) (string, error) {
	var v string
	err := t.tx.QueryRow(`SELECT value FROM kv WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// Set stores a kv value.
func (t *Tx) Set(key, value string) error {
	_, err := t.tx.Exec(`INSERT INTO kv(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// GetTime returns a kv time (zero if unset).
func (t *Tx) GetTime(key string) (time.Time, error) {
	v, err := t.Get(key)
	if err != nil || v == "" {
		return time.Time{}, err
	}
	return parseTime(v)
}

// SetTime stores a kv time.
func (t *Tx) SetTime(key string, tm time.Time) error { return t.Set(key, fmtTime(tm)) }

// ThreadSince returns the thread's watermark (zero if never seen).
func (t *Tx) ThreadSince(key string) (time.Time, error) {
	var v string
	err := t.tx.QueryRow(`SELECT since FROM threads WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return parseTime(v)
}

// SetThreadSince advances the thread's watermark.
func (t *Tx) SetThreadSince(key string, since time.Time) error {
	_, err := t.tx.Exec(`INSERT INTO threads(key, since) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET since = excluded.since`, key, fmtTime(since))
	return err
}

// Seen reports whether the event ID has already been handled.
func (t *Tx) Seen(id string) (bool, error) {
	var one int
	err := t.tx.QueryRow(`SELECT 1 FROM events WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Rec is one handled event.
type Rec struct {
	ID, Type, Ref string
	Notified      bool
	Route         string // comma-separated
	At            time.Time
	// Payload, when set, queues the event in the outbox for Route; see Pending.
	Payload []byte
	// HoldUntil delays delivery (quiet hours); zero means send now.
	HoldUntil time.Time
	// Digest sends it in a summary with the other held events.
	Digest bool
}

// Record marks an event handled.
func (t *Tx) Record(r Rec) error {
	next := r.At
	if r.HoldUntil.After(next) {
		next = r.HoldUntil
	}
	_, err := t.tx.Exec(`INSERT OR IGNORE INTO events(id, type, ref, notified, route, at, payload, pending, next_try, digest)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Type, r.Ref, b2i(r.Notified), r.Route, fmtTime(r.At), string(r.Payload), b2i(len(r.Payload) > 0), fmtTime(next), b2i(r.Digest))
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// PRReady is the last known readiness of one PR.
type PRReady struct {
	Known     bool
	Ready     bool
	HeadSHA   string
	ChangedAt time.Time
}

// PRReadiness returns the stored readiness for a PR node.
func (t *Tx) PRReadiness(nodeID string) (PRReady, error) {
	var r PRReady
	var ready int
	var changed string
	err := t.tx.QueryRow(`SELECT ready, head_sha, changed_at FROM pr_ready WHERE node_id = ?`, nodeID).Scan(&ready, &r.HeadSHA, &changed)
	if errors.Is(err, sql.ErrNoRows) {
		return PRReady{}, nil
	}
	if err != nil {
		return PRReady{}, err
	}
	r.Known, r.Ready = true, ready == 1
	r.ChangedAt, err = parseTime(changed)
	return r, err
}

// SetPRReadiness stores readiness; changedAt only moves when ready flips.
func (t *Tx) SetPRReadiness(nodeID, ref string, ready bool, headSHA string, now time.Time) error {
	prev, err := t.PRReadiness(nodeID)
	if err != nil {
		return err
	}
	changed := now
	if prev.Known && prev.Ready == ready {
		changed = prev.ChangedAt
	}
	r := 0
	if ready {
		r = 1
	}
	_, err = t.tx.Exec(`INSERT INTO pr_ready(node_id, ref, ready, head_sha, changed_at, seen_at) VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(node_id) DO UPDATE SET ref = excluded.ref, ready = excluded.ready, head_sha = excluded.head_sha,
		changed_at = excluded.changed_at, seen_at = excluded.seen_at`,
		nodeID, ref, r, headSHA, fmtTime(changed), fmtTime(now))
	return err
}

// Prune drops dedupe and thread rows older than keep.
func (t *Tx) Prune(now time.Time, keep time.Duration) error {
	cutoff := fmtTime(now.Add(-keep))
	if _, err := t.tx.Exec(`DELETE FROM events WHERE at < ? AND pending = 0`, cutoff); err != nil {
		return err
	}
	if _, err := t.tx.Exec(`DELETE FROM deliveries WHERE event_id NOT IN (SELECT id FROM events)`); err != nil {
		return err
	}
	_, err := t.tx.Exec(`DELETE FROM threads WHERE since < ?`, cutoff)
	return err
}

// PrunePRs drops PRs not seen since cycleStart (closed or merged). Call it
// only after a successful fetch of the open PRs.
func (t *Tx) PrunePRs(cycleStart time.Time) error {
	_, err := t.tx.Exec(`DELETE FROM pr_ready WHERE seen_at < ?`, fmtTime(cycleStart))
	return err
}

// LastNudge returns when a PR last nudged the maintainers, if ever.
func (t *Tx) LastNudge(nodeID string) (known bool, at time.Time, err error) {
	var v string
	err = t.tx.QueryRow(`SELECT nudged_at FROM pr_nudges WHERE node_id = ?`, nodeID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, time.Time{}, nil
	}
	if err != nil {
		return false, time.Time{}, err
	}
	at, err = parseTime(v)
	return true, at, err
}

// SetNudge records a PR's last nudge time and that it was seen now.
func (t *Tx) SetNudge(nodeID, ref string, nudgedAt, now time.Time) error {
	_, err := t.tx.Exec(`INSERT INTO pr_nudges(node_id, ref, nudged_at, seen_at) VALUES(?, ?, ?, ?)
		ON CONFLICT(node_id) DO UPDATE SET ref = excluded.ref, nudged_at = excluded.nudged_at, seen_at = excluded.seen_at`,
		nodeID, ref, fmtTime(nudgedAt), fmtTime(now))
	return err
}

// PruneNudges drops PRs not seen since cycleStart (closed or merged). Call
// it only after a successful fetch of the open PRs.
func (t *Tx) PruneNudges(cycleStart time.Time) error {
	_, err := t.tx.Exec(`DELETE FROM pr_nudges WHERE seen_at < ?`, fmtTime(cycleStart))
	return err
}

// ReviewRequest returns what's known about an open review request on a PR.
func (t *Tx) ReviewRequest(nodeID string) (known bool, requestedAt time.Time, err error) {
	var v string
	err = t.tx.QueryRow(`SELECT requested_at FROM review_requests WHERE node_id = ?`, nodeID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, time.Time{}, nil
	}
	if err != nil {
		return false, time.Time{}, err
	}
	requestedAt, err = parseTime(v)
	return true, requestedAt, err
}

// SetReviewRequest records an open review request as seen at now.
func (t *Tx) SetReviewRequest(nodeID, ref string, requestedAt, now time.Time) error {
	_, err := t.tx.Exec(`INSERT INTO review_requests(node_id, ref, requested_at, seen_at) VALUES(?, ?, ?, ?)
		ON CONFLICT(node_id) DO UPDATE SET ref = excluded.ref, requested_at = excluded.requested_at, seen_at = excluded.seen_at`,
		nodeID, ref, fmtTime(requestedAt), fmtTime(now))
	return err
}

// PruneReviewRequests forgets requests not seen since cycleStart (reviewed,
// withdrawn, or the PR closed), so a later re-request fires again. Call it
// only after a successful fetch.
func (t *Tx) PruneReviewRequests(cycleStart time.Time) error {
	_, err := t.tx.Exec(`DELETE FROM review_requests WHERE seen_at < ?`, fmtTime(cycleStart))
	return err
}
