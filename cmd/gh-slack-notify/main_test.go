package main

import "testing"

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
