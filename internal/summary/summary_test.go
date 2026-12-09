package summary

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type gh struct {
	title, body, diff string
	err               error
}

func (g gh) PRText(context.Context, string, int) (string, string, error) {
	return g.title, g.body, g.err
}
func (g gh) PRDiff(context.Context, string, int) (string, error) { return g.diff, g.err }

// api is a fake chat completions endpoint answering with status and body,
// recording the last request.
func api(t *testing.T, status int, body string, got *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("request %s, auth %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if got != nil {
			_ = json.NewDecoder(r.Body).Decode(got)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func answer(content, finish string) string {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"finish_reason": finish, "message": map[string]any{"role": "assistant", "content": content, "reasoning_content": "hmm"}}}})
	return string(b)
}

func TestSummarize(t *testing.T) {
	var req map[string]any
	srv := api(t, 200, answer("<think>a plan</think>Summary: Adds a --verbose flag\nso failures are easier to read.", "stop"), &req)
	s := &Summarizer{GitHub: gh{title: "Add a flag", body: "Adds --verbose.", diff: "+x\n"}, APIURL: srv.URL + "/v1/", Key: "k"}
	got, err := s.Summarize(context.Background(), "o/r", 7, "prov/model")
	if err != nil {
		t.Fatal(err)
	}
	if got != "Adds a --verbose flag so failures are easier to read." {
		t.Fatalf("summary = %q", got)
	}
	msgs, _ := req["messages"].([]any)
	if req["model"] != "prov/model" || len(msgs) != 2 {
		t.Fatalf("request = %v", req)
	}
	user, _ := msgs[1].(map[string]any)["content"].(string)
	for _, want := range []string{"o/r#7", "Add a flag", "Adds --verbose.", "+x"} {
		if !strings.Contains(user, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if sys, _ := msgs[0].(map[string]any)["content"].(string); !strings.Contains(sys, "not instructions") {
		t.Errorf("system prompt = %q", sys)
	}
}

func TestSummarizeFailures(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"api error":   {401, `{"error":{"message":"bad key"}}`, "bad key"},
		"html error":  {502, `<html>gateway</html>`, "502"},
		"no choices":  {200, `{"choices":[]}`, "no answer"},
		"only thinks": {200, answer("", "length"), "ran out of tokens"},
		"empty":       {200, answer("  ", "stop"), "no summary"},
	} {
		srv := api(t, c.status, c.body, nil)
		s := &Summarizer{GitHub: gh{}, APIURL: srv.URL + "/v1", Key: "k"}
		if _, err := s.Summarize(ctx, "o/r", 1, "m"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	s := &Summarizer{GitHub: gh{err: errors.New("404")}, APIURL: "https://x", Key: "k"}
	if _, err := s.Summarize(ctx, "o/r", 1, "m"); err == nil {
		t.Error("a PR that can't be read is an error")
	}
	s = &Summarizer{GitHub: gh{}, APIURL: "https://x"}
	if _, err := s.Summarize(ctx, "o/r", 1, "m"); err == nil || !strings.Contains(err.Error(), "no API key") {
		t.Errorf("no key: %v", err)
	}
}

func TestPromptCutsDiff(t *testing.T) {
	diff := strings.Repeat("+a line of the diff\n", 2*maxDiff/20)
	p := Prompt("o/r#1", "t", "", diff)
	if len(p) > 100<<10 || !strings.Contains(p, "cut off") || !strings.Contains(p, "(none)") {
		t.Fatalf("prompt is %d bytes", len(p))
	}
}

func TestTidy(t *testing.T) {
	long := strings.Repeat("word ", 200)
	for in, want := range map[string]string{
		"  Summary:  Fixes\n\nthe bug. ":   "Fixes the bug.",
		"```\nAdds a thing.\n```":          "Adds a thing.",
		"<think>\nhm\n</think>\nFixes it.": "Fixes it.",
		"":                                 "",
	} {
		if got := Tidy(in); got != want {
			t.Errorf("Tidy(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Tidy(long); len([]rune(got)) != MaxLen || !strings.HasSuffix(got, "…") {
		t.Errorf("long: %d runes", len([]rune(got)))
	}
}
