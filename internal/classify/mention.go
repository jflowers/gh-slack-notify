package classify

import (
	"regexp"
	"strings"
)

var (
	fencedCode = regexp.MustCompile("(?s)(```|~~~).*?(```|~~~|$)")
	inlineCode = regexp.MustCompile("`[^`\n]*`")
)

// Mentions reports whether markdown body @-mentions login. Mentions inside
// code (fenced or inline) and quoted lines ("> …") don't count, so a reply
// quoting someone else's mention of you doesn't fire again.
func Mentions(body, login string) bool {
	if login == "" || !strings.Contains(strings.ToLower(body), "@"+strings.ToLower(login)) {
		return false
	}
	body = fencedCode.ReplaceAllString(body, "")
	body = inlineCode.ReplaceAllString(body, "")
	var kept []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), ">") {
			continue
		}
		kept = append(kept, line)
	}
	re := regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_/@.-])@` + regexp.QuoteMeta(login) + `(?:$|[^A-Za-z0-9_-])`)
	return re.MatchString(strings.Join(kept, "\n"))
}
