package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNotificationsPagingAnd304(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing auth header")
		}
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		if r.Header.Get("If-Modified-Since") == "then" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if r.URL.Query().Get("all") != "true" {
			t.Errorf("all=true missing: %s", r.URL)
		}
		w.Header().Set("Last-Modified", "now")
		w.Header().Set("X-Poll-Interval", "60")
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", fmt.Sprintf(`<%s/notifications?all=true&page=2>; rel="next", <x>; rel="last"`, srv.URL))
			fmt.Fprint(w, `[{"id":"1","subject":{"type":"PullRequest","url":"https://api.github.com/repos/o/r/pulls/42"},"repository":{"full_name":"o/r"}}]`)
			return
		}
		fmt.Fprint(w, `[{"id":"2","subject":{"type":"Issue","url":"https://api.github.com/repos/o/r/issues/7"},"repository":{"full_name":"o/r"}}]`)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")

	res, err := c.Notifications(context.Background(), time.Now(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Threads) != 2 || res.Threads[0].Number() != 42 || res.Threads[1].Number() != 7 {
		t.Fatalf("threads = %+v", res.Threads)
	}
	if res.LastModified != "now" || res.PollInterval != time.Minute {
		t.Errorf("headers: %+v", res)
	}

	res, err = c.Notifications(context.Background(), time.Now(), "then")
	if err != nil || !res.NotModified {
		t.Fatalf("want 304 handling, got %+v %v", res, err)
	}
}

func TestSSOError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-GitHub-SSO", "required; url=https://github.com/orgs/x/sso?authorization_request=abc")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"Resource protected by organization SAML enforcement."}`)
	}))
	defer srv.Close()
	_, err := New(srv.URL, "tok").Issue(context.Background(), "x/y", 1)
	if !IsSSO(err) || !strings.Contains(err.Error(), "authorization_request=abc") {
		t.Fatalf("want SSO error, got %v", err)
	}
}

func TestNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	}))
	defer srv.Close()
	_, err := New(srv.URL, "tok").Issue(context.Background(), "x/y", 1)
	if !IsNotFound(err) || IsSSO(err) {
		t.Fatalf("want 404, got %v", err)
	}
}

func TestOrgsSSOPartial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-GitHub-SSO", "partial-results; organizations=111,222")
		fmt.Fprint(w, `[{"login":"open-org"}]`)
	}))
	defer srv.Close()
	res, err := New(srv.URL, "tok").Orgs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Logins) != 1 || strings.Join(res.SSOBlockedID, ",") != "111,222" {
		t.Fatalf("got %+v", res)
	}
}

func TestMyOpenPRs(t *testing.T) {
	var searches, details int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if !strings.Contains(r.Header.Get("Accept"), "merge-info-preview") {
			t.Errorf("missing merge-info preview accept header")
		}
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(b, &req)
		if strings.Contains(req.Query, "p0: node(id: $id0)") {
			details++
			if len(req.Variables) != 1 || req.Variables["id0"] != "PR_1" {
				t.Errorf("details requested for %v, want only PR_1", req.Variables)
			}
			if !strings.Contains(req.Query, "isRequired(pullRequestId: $id0)") {
				t.Errorf("isRequired not asked of PR_1: %s", req.Query)
			}
			fmt.Fprint(w, `{"data":{"p0":{"id":"PR_1","mergeable":"MERGEABLE","mergeStateStatus":"BLOCKED","headRefOid":"abc",
			  "commits":{"nodes":[{"commit":{"statusCheckRollup":{"state":"FAILURE","contexts":{"pageInfo":{"hasNextPage":false},"nodes":[
			    {"status":"COMPLETED","conclusion":"SUCCESS","isRequired":true},
			    {"status":"COMPLETED","conclusion":"FAILURE","isRequired":false},
			    {"state":"SUCCESS","isRequired":true}]}}}}]}}}}`)
			return
		}
		searches++
		if !strings.Contains(req.Variables["q"].(string), "author:jflowers") {
			t.Errorf("query = %v", req.Variables["q"])
		}
		if req.Variables["after"] == nil {
			fmt.Fprint(w, `{"data":{"search":{"pageInfo":{"hasNextPage":true,"endCursor":"c1"},"nodes":[
			  {"id":"PR_1","number":5,"title":"T","url":"u","isDraft":false,"reviewDecision":null,
			   "repository":{"nameWithOwner":"o/r"},"labels":{"nodes":[{"name":"docs"}]},
			   "latestOpinionatedReviews":{"nodes":[{"state":"APPROVED"},{"state":"APPROVED"}]}},
			  {}]}}}`)
			return
		}
		fmt.Fprint(w, `{"data":{"search":{"pageInfo":{"hasNextPage":false},"nodes":[
		  {"id":"PR_2","number":6,"isDraft":true,"repository":{"nameWithOwner":"o/r"},"latestOpinionatedReviews":{"nodes":[{"state":"CHANGES_REQUESTED"}]}}]}}}`)
	}))
	defer srv.Close()
	prs, err := New(srv.URL, "tok").MyOpenPRs(context.Background(), "jflowers", func(p PR) bool { return !p.Draft })
	if err != nil {
		t.Fatal(err)
	}
	if searches != 2 || details != 1 || len(prs) != 2 {
		t.Fatalf("searches=%d details=%d prs=%+v", searches, details, prs)
	}
	if p := prs[0]; !p.Detailed || p.ChecksState != "FAILURE" || p.RequiredChecksState != "SUCCESS" || p.Labels[0] != "docs" || p.Approvals != 2 || p.MergeStateStatus != "BLOCKED" {
		t.Errorf("pr0 = %+v", p)
	}
	if p := prs[1]; p.Detailed || p.ChangesReqs != 1 {
		t.Errorf("pr1 = %+v", p)
	}
}

func TestGraphQLRejectsMutations(t *testing.T) {
	err := New("http://unused", "tok").GraphQL(context.Background(), "mutation { x }", nil, &struct{}{})
	if err == nil {
		t.Fatal("mutations must be refused")
	}
}

func TestZeroSinceOmitted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("since") {
			t.Errorf("zero since sent: %s", r.URL)
		}
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()
	if _, err := New(srv.URL, "tok").IssueComments(context.Background(), "o/r", 1, time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func TestRetriesGatewayErrors(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch {
		case r.URL.Path == "/graphql" && calls == 1:
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, "<html><body><h1>502 Bad Gateway</h1></body></html>")
		case r.URL.Path == "/graphql":
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), "viewer") {
				t.Errorf("retry lost the request body: %q", b)
			}
			io.WriteString(w, `{"data":{"viewer":{"login":"jflowers"}}}`)
		default:
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, "<html>nope</html>")
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "t")
	c.RetryDelays = []time.Duration{time.Millisecond, time.Millisecond}

	var out struct{ Viewer struct{ Login string } }
	if err := c.GraphQL(context.Background(), `query { viewer { login } }`, nil, &out); err != nil || out.Viewer.Login != "jflowers" {
		t.Fatalf("one 502 should be retried: %v %+v", err, out)
	}

	calls = 0
	_, err := c.Issue(context.Background(), "o/r", 1)
	if calls != 3 {
		t.Errorf("want 1 try + 2 retries, got %d calls", calls)
	}
	if err == nil || strings.Contains(err.Error(), "<html") || !strings.Contains(err.Error(), "Bad Gateway") {
		t.Errorf("error should be short and readable: %v", err)
	}
}

func TestNoRetryOnClientErrors(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"Not Found"}`)
	}))
	defer srv.Close()
	c := New(srv.URL, "t")
	c.RetryDelays = []time.Duration{time.Millisecond}
	if _, err := c.Issue(context.Background(), "o/r", 1); !IsNotFound(err) || calls != 1 {
		t.Fatalf("404 must not be retried: %v, %d calls", err, calls)
	}
}

func TestReviewRequests(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(b, &req)
		queries = append(queries, req.Variables["q"].(string))
		var q struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(b, &q)
		if teamsAsked := strings.Contains(q.Query, "on Team"); teamsAsked != strings.HasPrefix(req.Variables["q"].(string), "is:pr is:open archived:false review-requested") {
			t.Errorf("team fields must be requested only with teams (they need read:org): %s", q.Query)
		}
		fmt.Fprint(w, `{"data":{"search":{"pageInfo":{"hasNextPage":false},"nodes":[
		  {"id":"PR_9","number":9,"title":"Add X","url":"https://github.com/o/r/pull/9","isDraft":false,
		   "author":{"login":"alice"},"repository":{"nameWithOwner":"o/r"},"labels":{"nodes":[]},
		   "timelineItems":{"nodes":[
		     {"createdAt":"2026-11-10T10:00:00Z","actor":{"login":"alice"},"requestedReviewer":{"__typename":"User","login":"jflowers"}},
		     {"createdAt":"2026-11-11T10:00:00Z","actor":{"login":"bot"},"requestedReviewer":{"__typename":"Team","slug":"core","organization":{"login":"o"}}},
		     {"createdAt":"2026-11-12T10:00:00Z","actor":{"login":"alice"},"requestedReviewer":{"__typename":"User","login":"someone-else"}},
		     {"createdAt":"2026-11-13T10:00:00Z","actor":{"login":"carol"},"requestedReviewer":{"__typename":"User","login":"JFlowers"}}]}},
		  {"id":"PR_11","number":11,"title":"bump","url":"u","author":{"login":"dependabot"},"repository":{"nameWithOwner":"o/r"},
		   "timelineItems":{"nodes":[{"createdAt":"2026-11-13T10:00:00Z","actor":{"__typename":"Bot","login":"dependabot"},"requestedReviewer":{"__typename":"User","login":"jflowers"}}]}},
		  {"id":"PR_10","number":10,"title":"Old","url":"u","author":null,"repository":{"nameWithOwner":"o/r"},
		   "timelineItems":{"nodes":[]}},
		  {}]}}}`)
	}))
	defer srv.Close()
	c := New(srv.URL, "t")

	rrs, err := c.ReviewRequests(context.Background(), "jflowers", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rrs) != 3 || !strings.Contains(queries[0], "user-review-requested:jflowers") {
		t.Fatalf("got %d results for %q", len(rrs), queries[0])
	}
	r := rrs[0]
	want := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	if r.Author != "alice" || r.Requester != "carol" || !r.RequestedAt.Equal(want) || r.Team != "" {
		t.Errorf("should take the latest request naming me (case-insensitive): %+v", r)
	}
	if rrs[1].Requester != "dependabot[bot]" {
		t.Errorf("bots need the [bot] suffix so ignore_authors matches: %q", rrs[1].Requester)
	}
	if rrs[2].Requester != "" || !rrs[2].RequestedAt.IsZero() || rrs[2].Author != "" {
		t.Errorf("no timeline: %+v", rrs[2])
	}

	// With teams, the search widens; a later direct request still wins.
	rrs, _ = c.ReviewRequests(context.Background(), "jflowers", true)
	if !strings.Contains(queries[1], " review-requested:jflowers") || rrs[0].Requester != "carol" {
		t.Errorf("teams: q=%q %+v", queries[1], rrs[0])
	}
}

func TestMergedPRs(t *testing.T) {
	var q string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(b, &req)
		q = req.Variables["q"].(string)
		fmt.Fprint(w, `{"data":{"search":{"pageInfo":{"hasNextPage":false},"nodes":[
		  {"id":"PR_9","number":9,"title":"Add X","url":"https://github.com/o/r/pull/9","mergedAt":"2026-11-13T10:00:00Z",
		   "author":{"login":"jflowers"},"mergedBy":{"__typename":"User","login":"alice"},
		   "repository":{"nameWithOwner":"o/r"},"labels":{"nodes":[{"name":"bug"}]}},
		  {"id":"PR_10","number":10,"title":"Queue","url":"u","mergedAt":"2026-11-13T11:00:00Z",
		   "author":{"login":"jflowers"},"mergedBy":{"__typename":"Bot","login":"github-merge-queue"},"repository":{"nameWithOwner":"o/r"},
		   "timelineItems":{"nodes":[{"__typename":"AddedToMergeQueueEvent"},{"__typename":"RemovedFromMergeQueueEvent","reason":"merged"}]}},
		  {"id":"PR_11","number":11,"title":"Ghost","url":"u","mergedAt":"2026-11-13T12:00:00Z","author":null,"mergedBy":null,"repository":{"nameWithOwner":"o/r"}},
		  {}]}}}`)
	}))
	defer srv.Close()
	since := time.Date(2026, 11, 13, 9, 30, 0, 0, time.FixedZone("EST", -5*3600))
	ms, err := New(srv.URL, "t").MergedPRs(context.Background(), "jflowers", since)
	if err != nil {
		t.Fatal(err)
	}
	if q != "is:pr is:merged author:jflowers merged:>=2026-11-13T14:30:00Z" {
		t.Errorf("query: %q", q)
	}
	if len(ms) != 3 {
		t.Fatalf("got %d", len(ms))
	}
	m := ms[0]
	if m.MergedBy != "alice" || m.Author != "jflowers" || m.Repo != "o/r" || len(m.Labels) != 1 || !m.MergedAt.Equal(time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("merge: %+v", m)
	}
	if ms[1].MergedBy != "github-merge-queue[bot]" || ms[1].Via != ViaMergeQueue || ms[0].Via != "" {
		t.Errorf("bots need the [bot] suffix, and the queue should show in Via: %+v / %+v", ms[1], ms[0])
	}
	if ms[2].MergedBy != "" || ms[2].Author != "" {
		t.Errorf("nulls: %+v", ms[2])
	}
}

func TestMergedVia(t *testing.T) {
	type ev = struct {
		Typename string `json:"__typename"`
		Reason   string `json:"reason"`
	}
	for _, c := range []struct {
		name   string
		events []ev
		want   string
	}{
		{"clicked", nil, ""},
		{"auto-merge", []ev{{Typename: "AutoMergeEnabledEvent"}}, ViaAutoMerge},
		{"auto-merge turned off, then clicked", []ev{{Typename: "AutoMergeEnabledEvent"}, {Typename: "AutoMergeDisabledEvent"}}, ""},
		{"queue merged it", []ev{{Typename: "AddedToMergeQueueEvent"}, {Typename: "RemovedFromMergeQueueEvent", Reason: "MERGED"}}, ViaMergeQueue},
		{"still queued", []ev{{Typename: "AddedToMergeQueueEvent"}}, ViaMergeQueue},
		{"dequeued, then clicked", []ev{{Typename: "AddedToMergeQueueEvent"}, {Typename: "RemovedFromMergeQueueEvent", Reason: "manually removed"}}, ""},
	} {
		if got := mergedVia(c.events); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestPRDetailsPagesReviewThreads(t *testing.T) {
	resolved := func(n int) string {
		return strings.TrimSuffix(strings.Repeat(`{"isResolved":true},`, n), ",")
	}
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(b, &req)
		switch {
		case strings.Contains(req.Query, "search("):
			fmt.Fprint(w, `{"data":{"search":{"pageInfo":{"hasNextPage":false},"nodes":[
			  {"id":"PR_A","number":1,"repository":{"nameWithOwner":"o/r"}},
			  {"id":"PR_B","number":2,"repository":{"nameWithOwner":"o/r"}}]}}}`)
		case strings.Contains(req.Query, "p0: node(id: $id0)"):
			page := `{"pageInfo":{"hasNextPage":true,"endCursor":"c1"},"nodes":[` + resolved(100) + `]}`
			fmt.Fprintf(w, `{"data":{"p0":{"id":"PR_A","reviewThreads":%s},"p1":{"id":"PR_B","reviewThreads":%s}}}`, page, page)
		case strings.Contains(req.Query, "node(id:"):
			id, after := req.Variables["id"].(string), req.Variables["after"].(string)
			pages = append(pages, id+"@"+after)
			switch {
			case id == "PR_A" && after == "c1": // all resolved, one more page
				fmt.Fprintf(w, `{"data":{"node":{"reviewThreads":{"pageInfo":{"hasNextPage":true,"endCursor":"c2"},"nodes":[%s]}}}}`, resolved(100))
			case id == "PR_A" && after == "c2":
				fmt.Fprintf(w, `{"data":{"node":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[%s]}}}}`, resolved(37))
			case id == "PR_B" && after == "c1": // an open thread, then more pages not read
				fmt.Fprint(w, `{"data":{"node":{"reviewThreads":{"pageInfo":{"hasNextPage":true,"endCursor":"c2"},"nodes":[{"isResolved":true},{"isResolved":false}]}}}}`)
			default:
				t.Errorf("unexpected thread page %s@%s", id, after)
			}
		default:
			t.Errorf("unexpected query %s", req.Query)
		}
	}))
	defer srv.Close()
	prs, err := New(srv.URL, "tok").MyOpenPRs(context.Background(), "me", func(PR) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if prs[0].UnresolvedThreads != 0 || prs[1].UnresolvedThreads != 1 {
		t.Errorf("unresolved = %d, %d; want 0, 1", prs[0].UnresolvedThreads, prs[1].UnresolvedThreads)
	}
	if got := strings.Join(pages, " "); got != "PR_A@c1 PR_A@c2 PR_B@c1" {
		t.Errorf("thread pages = %s", got)
	}
}

func TestPRDiff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/x/y/pulls/3" || r.Header.Get("Accept") != "application/vnd.github.diff" {
			t.Errorf("request %s accept %q", r.URL.Path, r.Header.Get("Accept"))
		}
		fmt.Fprint(w, "diff --git a/f b/f\n+new\n")
	}))
	defer srv.Close()
	got, err := New(srv.URL, "tok").PRDiff(context.Background(), "x/y", 3)
	if err != nil || got != "diff --git a/f b/f\n+new\n" {
		t.Fatalf("diff = %q, %v", got, err)
	}
}

func TestRequiredChecks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/x/y/rules/branches/main":
			fmt.Fprint(w, `[{"type":"pull_request"},{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"semgrep"},{"context":"behaviour-github-emulator"}]}}]`)
		case "/repos/x/y/branches/main":
			fmt.Fprint(w, `{"protection":{"required_status_checks":{"contexts":["semgrep","ci/legacy"]}}}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	got, err := New(srv.URL, "tok").RequiredChecks(context.Background(), "x/y", "main")
	if err != nil || strings.Join(got, ",") != "semgrep,behaviour-github-emulator,ci/legacy" {
		t.Fatalf("required = %v, %v", got, err)
	}
}

// A private repo on a free plan has no branch rules: GitHub answers 403
// "Upgrade to GitHub Pro…", and only classic protection counts.
func TestRequiredChecksWithoutRulesOnPlan(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/x/y/rules/branches/main":
			w.WriteHeader(403)
			fmt.Fprint(w, `{"message":"Upgrade to GitHub Pro or make this repository public to enable this feature.","status":"403"}`)
		case "/repos/x/y/branches/main":
			fmt.Fprint(w, `{"protection":{"required_status_checks":{"contexts":["ci/legacy"]}}}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	got, err := New(srv.URL, "tok").RequiredChecks(context.Background(), "x/y", "main")
	if err != nil || strings.Join(got, ",") != "ci/legacy" {
		t.Fatalf("required = %v, %v", got, err)
	}
}

func TestRequiredChecksOtherForbiddenFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		fmt.Fprint(w, `{"message":"Resource not accessible by personal access token"}`)
	}))
	defer srv.Close()
	if _, err := New(srv.URL, "tok").RequiredChecks(context.Background(), "x/y", "main"); err == nil {
		t.Fatal("a 403 that isn't about the plan must be an error")
	}
}
