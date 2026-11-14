package state

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// A database written by M1 (user_version 0) gains the outbox on open, and
// its rows survive.
func TestMigrateFromM1(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.db")
	old, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`INSERT INTO events(id, type, ref, notified, route, at) VALUES('comment:1','comment','o/r#1',1,'dm','2026-11-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	tx, _ := db.Begin(ctx)
	if seen, _ := tx.Seen("comment:1"); !seen {
		t.Error("old row lost")
	}
	now := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	if err := tx.Record(Rec{ID: "comment:2", Type: "comment", Ref: "o/r#1", Notified: true, Route: "dm,#x", At: now, Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	tx.Commit()

	q, err := db.Pending(ctx, now)
	if err != nil || len(q) != 1 || q[0].ID != "comment:2" || len(q[0].Routes) != 2 {
		t.Fatalf("pending: %+v %v", q, err)
	}
	db.Delivered(ctx, "comment:2", "dm", "D1", "1.0", "", now)
	q, _ = db.Pending(ctx, now)
	if len(q[0].Routes) != 1 || q[0].Routes[0] != "#x" {
		t.Fatalf("delivered route still pending: %+v", q)
	}
	db.Done(ctx, "comment:2", "")
	if n, _ := db.Backlog(ctx); n != 0 {
		t.Fatalf("backlog %d", n)
	}

	// Reopening is a no-op.
	db.Close()
	if db, err = Open(p); err != nil {
		t.Fatal(err)
	}
}
