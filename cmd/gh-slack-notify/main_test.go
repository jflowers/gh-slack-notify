package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseThreadURL(t *testing.T) {
	cases := []struct {
		in   string
		repo string
		n    int
	}{
		{"https://github.com/complytime/complyctl/pull/412", "complytime/complyctl", 412},
		{"https://github.com/o/r/issues/7#issuecomment-1", "o/r", 7},
		{"https://github.com/o/r/pull/9/files", "o/r", 9},
		{"o/r#12", "o/r", 12},
	}
	for _, c := range cases {
		repo, n, err := parseThreadURL(c.in)
		if err != nil || repo != c.repo || n != c.n {
			t.Errorf("%s → %s %d %v", c.in, repo, n, err)
		}
	}
	for _, bad := range []string{"https://github.com/o/r", "nope", "https://github.com/o/r/discussions/3"} {
		if _, _, err := parseThreadURL(bad); err == nil {
			t.Errorf("%s: expected an error", bad)
		}
	}
}

func TestTokenOrder(t *testing.T) {
	kc := map[string]string{}
	keychainLookup = func(account string) (string, error) {
		if v, ok := kc[account]; ok {
			return v, nil
		}
		return "", errors.New("not found")
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("SLACK_BOT_TOKEN", "")

	if _, _, err := slackToken(globals{}); err == nil || !strings.Contains(err.Error(), "security add-generic-password") {
		t.Errorf("missing token should say how to store one: %v", err)
	}

	kc["slack-token"] = "xoxb-from-keychain"
	if tok, src, err := slackToken(globals{}); err != nil || tok != "xoxb-from-keychain" || !strings.Contains(src, "Keychain") {
		t.Errorf("keychain: %q %q %v", tok, src, err)
	}

	t.Setenv("SLACK_BOT_TOKEN", "xoxb-from-env")
	if tok, _, _ := slackToken(globals{}); tok != "xoxb-from-env" {
		t.Errorf("env should beat the keychain, got %q", tok)
	}

	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "slack-token"), []byte("xoxb-from-systemd\n"), 0o600)
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	if tok, src, _ := slackToken(globals{}); tok != "xoxb-from-systemd" || !strings.Contains(src, "systemd") {
		t.Errorf("systemd credential should win: %q %q", tok, src)
	}

	kc["slack-token"] = "xoxp-user-token"
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("SLACK_BOT_TOKEN", "")
	if _, _, err := slackToken(globals{}); err == nil {
		t.Error("a user token must be rejected")
	}
}
