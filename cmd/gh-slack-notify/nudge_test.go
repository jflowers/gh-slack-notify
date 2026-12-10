package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jflowers/gh-slack-notify/internal/state"
)

const nudgeTestConfig = `[github]
user = "jflowers"

[needs_maintainer]
mention_name = "fullsend-maintainers"
remind_after = "24h"

[[rule]]
name = "nudges"
[rule.match]
orgs = ["fullsend-ai"]
events = ["needs_maintainer"]
[rule.then]
notify = true
route = ["webhook:fullsend"]
`

func nudgeGlobals(t *testing.T) globals {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfg, []byte(nudgeTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	return globals{configPath: cfg, statePath: filepath.Join(dir, "state.db")}
}

func runJSON(t *testing.T, g globals, args []string, v any) {
	t.Helper()
	var out bytes.Buffer
	if err := run(append([]string{"--config", g.configPath, "--state", g.statePath}, args...), &out); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), v); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
}

func TestNudgeCommand(t *testing.T) {
	g := nudgeGlobals(t)

	var st NudgeStatus
	runJSON(t, g, []string{"nudge", "--status", "--json", "https://github.com/fullsend-ai/fullsend/pull/7"}, &st)
	if st.Ref != "fullsend-ai/fullsend#7" || st.LastNudged != nil || st.Nudges != 0 || st.HistoryDays != 30 ||
		len(st.Routes) != 1 || st.Routes[0] != "webhook:fullsend" || st.Unrouted != "" || st.RemindAfter != "24h0m0s" {
		t.Fatalf("never nudged: %+v", st)
	}

	runJSON(t, g, []string{"nudge", "--status", "--json", "jflowers/gh-hud#3"}, &st)
	if len(st.Routes) != 0 || st.Unrouted == "" || st.NextReminder != nil {
		t.Fatalf("no route for jflowers: %+v", st)
	}

	var res NudgeResult
	runJSON(t, g, []string{"nudge", "--json", "jflowers/gh-hud#3"}, &res)
	if res.State != state.ReqFailed || res.Error == "" {
		t.Fatalf("refused before asking the daemon: %+v", res)
	}

	// No daemon: the request stays open, and says so.
	runJSON(t, g, []string{"nudge", "--json", "--wait", "1s", "fullsend-ai/fullsend#7"}, &res)
	if res.State != state.ReqOpen {
		t.Fatalf("no daemon to pick it up: %+v", res)
	}
	runJSON(t, g, []string{"nudge", "--status", "--json", "fullsend-ai/fullsend#7"}, &st)
	if !st.Requested {
		t.Fatalf("the open request shows: %+v", st)
	}

	// A sent nudge, as the daemon records one.
	db, err := state.Open(g.statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	at := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
	tx, _ := db.Begin(ctx)
	if err := tx.Record(state.Rec{ID: "needs_maintainer:PR_1:1", Type: "needs_maintainer", Ref: "fullsend-ai/fullsend#7",
		Notified: true, Route: "webhook:fullsend", At: at, Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if err := tx.SetNudge("PR_1", "fullsend-ai/fullsend#7", at, at); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Delivered(ctx, "needs_maintainer:PR_1:1", "webhook:fullsend", "", "", "", at); err != nil {
		t.Fatal(err)
	}
	runJSON(t, g, []string{"nudge", "--status", "--json", "fullsend-ai/fullsend#7"}, &st)
	if st.LastNudged == nil || !st.LastNudged.Equal(at) || st.Nudges != 1 || st.LastByHand ||
		len(st.LastRoutes) != 1 || st.NextReminder == nil {
		t.Fatalf("last nudge: %+v", st)
	}
}
