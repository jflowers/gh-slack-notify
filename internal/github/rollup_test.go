package github

import (
	"encoding/json"
	"testing"
)

func TestRollupRunning(t *testing.T) {
	var r checkRollup
	// Like fullsend-ai/fullsend#10257 90 s in: the required checks are done,
	// optional ones are still running, and one has failed already.
	if err := json.Unmarshal([]byte(`{"state":"FAILURE","contexts":{"pageInfo":{"hasNextPage":false},"nodes":[
		{"status":"COMPLETED","conclusion":"SKIPPED","isRequired":true},
		{"status":"COMPLETED","conclusion":"SUCCESS","isRequired":true},
		{"status":"COMPLETED","conclusion":"FAILURE","isRequired":false},
		{"status":"IN_PROGRESS","isRequired":false},
		{"status":"QUEUED","isRequired":false},
		{"state":"PENDING","isRequired":false},
		{"state":"SUCCESS","isRequired":false}
	]}}`), &r); err != nil {
		t.Fatal(err)
	}
	if got := r.required(); got != "SUCCESS" {
		t.Errorf("required = %q", got)
	}
	if got := r.running(); got != 3 {
		t.Errorf("running = %d, want 3", got)
	}
	if got := r.names(); len(got) != 0 {
		t.Errorf("unnamed nodes give no names: %v", got)
	}
	r.Contexts.Nodes[0].Name, r.Contexts.Nodes[5].Context = "semgrep", "ci/legacy"
	if got := r.names(); len(got) != 2 || got[0] != "semgrep" || got[1] != "ci/legacy" {
		t.Errorf("names = %v", got)
	}
	r.Contexts.PageInfo.HasNextPage = true
	if r.running() != 0 {
		t.Error("past 100 checks, a FAILURE rollup says nothing about running ones")
	}
	r.State = "PENDING"
	if r.running() != 1 {
		t.Error("past 100 checks, a PENDING rollup means something is running")
	}
	var none *checkRollup
	if none.running() != 0 {
		t.Error("no rollup, nothing running")
	}
}
