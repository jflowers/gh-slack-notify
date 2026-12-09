package summary

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

// stream is an `opencode run --format json` stream with these text parts.
func stream(parts ...string) []byte {
	var b strings.Builder
	b.WriteString(`{"type":"step_start","sessionID":"ses_1"}` + "\n")
	for _, p := range parts {
		b.WriteString(`{"type":"text","part":{"text":"` + p + `"}}` + "\n")
	}
	return []byte(b.String())
}

func TestSummarize(t *testing.T) {
	dir := t.TempDir()
	var spec Spec
	s := &Summarizer{
		GitHub: gh{title: "Add a flag", body: "Adds --verbose.", diff: "+x\n"},
		Dir:    dir,
		Run: func(_ context.Context, sp Spec) ([]byte, error) {
			spec = sp
			return stream("Summary: Adds a --verbose flag", "so failures are easier to read."), nil
		},
	}
	got, err := s.Summarize(context.Background(), "o/r", 7, "prov/model")
	if err != nil {
		t.Fatal(err)
	}
	if got != "Adds a --verbose flag so failures are easier to read." {
		t.Fatalf("summary = %q", got)
	}
	if spec.Model != "prov/model" || !strings.Contains(spec.Prompt, "o/r#7") || !strings.Contains(spec.Prompt, "Add a flag") ||
		!strings.Contains(spec.Prompt, "Adds --verbose.") || !strings.Contains(spec.Prompt, "+x") {
		t.Fatalf("spec = %+v", spec)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "opencode", "agents", agentName+".md")); err != nil || !strings.Contains(string(b), `"*": deny`) {
		t.Fatalf("agent file: %v", err)
	}
}

func TestSummarizeFailures(t *testing.T) {
	s := &Summarizer{GitHub: gh{err: errors.New("404")}, Dir: t.TempDir()}
	if _, err := s.Summarize(context.Background(), "o/r", 1, ""); err == nil {
		t.Error("a PR that can't be read is an error")
	}
	s = &Summarizer{GitHub: gh{}, Dir: t.TempDir(), Run: func(context.Context, Spec) ([]byte, error) {
		return []byte(`{"type":"error","error":{"data":{"message":"model not found"}}}`), errors.New("exit 1")
	}}
	if _, err := s.Summarize(context.Background(), "o/r", 1, ""); err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Errorf("err = %v", err)
	}
	s.Run = func(context.Context, Spec) ([]byte, error) { return stream(), nil }
	if _, err := s.Summarize(context.Background(), "o/r", 1, ""); err == nil {
		t.Error("no text is no summary")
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
		"  Summary:  Fixes\n\nthe bug. ": "Fixes the bug.",
		"```\nAdds a thing.\n```":        "Adds a thing.",
		"":                               "",
	} {
		if got := Tidy(in); got != want {
			t.Errorf("Tidy(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Tidy(long); len([]rune(got)) != MaxLen || !strings.HasSuffix(got, "…") {
		t.Errorf("long: %d runes", len([]rune(got)))
	}
}

func TestScrubbedEnv(t *testing.T) {
	got := scrubbedEnv([]string{"HOME=/h", "GITHUB_TOKEN=x", "GH_TOKEN=y", "SLACK_BOT_TOKEN=z",
		"SLACK_WEBHOOK_FULLSEND=w", "CREDENTIALS_DIRECTORY=/c", "PATH=/bin"})
	if strings.Join(got, " ") != "HOME=/h PATH=/bin" {
		t.Fatalf("env = %v", got)
	}
}
