package config

import "strings"

// Glob matches s against pattern, case-insensitively. Only '*' (any run of
// characters, including '/') and '?' (one character) are special; everything
// else is literal, so "*[bot]" matches "dependabot[bot]" rather than being a
// character class.
func Glob(pattern, s string) bool {
	return globMatch([]rune(strings.ToLower(pattern)), []rune(strings.ToLower(s)))
}

func globMatch(p, s []rune) bool {
	// Iterative wildcard matching with single-star backtracking.
	pi, si := 0, 0
	star, mark := -1, 0
	for si < len(s) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == s[si]):
			pi++
			si++
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, si
			pi++
		case star >= 0:
			pi = star + 1
			mark++
			si = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// AnyGlob reports whether s matches any pattern.
func AnyGlob(patterns []string, s string) bool {
	for _, p := range patterns {
		if Glob(p, s) {
			return true
		}
	}
	return false
}
