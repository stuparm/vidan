package github

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// prTabs are the pull request page's tabs a URL may end with.
var prTabs = map[string]bool{"files": true, "commits": true, "checks": true, "changes": true}

// ParsePullURL reads a pull request's web URL,
// https://github.com/<owner>/<repo>/pull/<number>, optionally followed by one
// of its tabs (/files, /commits, /checks, /changes), a trailing slash, a
// query or a fragment. It returns the repository as "owner/name" and the
// number. Anything else is an error: another host or scheme, an API URL, an
// issue, a number that is not a plain positive decimal.
func ParsePullURL(raw string) (repo string, number int, err error) {
	bad := func(why string) (string, int, error) {
		return "", 0, fmt.Errorf("%q is not a pull request URL such as https://github.com/owner/repo/pull/123: %s", raw, why)
	}
	u, perr := url.Parse(strings.TrimSpace(raw))
	switch {
	case perr != nil:
		return bad(perr.Error())
	case u.Scheme != "https":
		return bad("the scheme must be https")
	case u.User != nil || u.Port() != "":
		return bad("no user or port allowed")
	case !strings.EqualFold(u.Hostname(), "github.com"):
		return bad("the host must be github.com")
	case u.RawPath != "" || strings.Contains(u.Path, "//"):
		return bad("the path has escapes or empty segments")
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/"), "/")
	if len(parts) == 5 && prTabs[parts[4]] {
		parts = parts[:4]
	}
	if len(parts) != 4 || parts[2] != "pull" {
		return bad("the path must be /<owner>/<repo>/pull/<number>")
	}
	owner, name, num := parts[0], parts[1], parts[3]
	if !validName(owner) || !validName(name) {
		return bad("owner and repo use only letters, digits, '.', '_' and '-'")
	}
	if num == "" || num[0] == '0' || strings.TrimLeft(num, "0123456789") != "" || len(num) > 9 {
		return bad("the number must be a positive decimal")
	}
	n, cerr := strconv.Atoi(num)
	if cerr != nil || n <= 0 {
		return bad("the number must be a positive decimal")
	}
	return owner + "/" + name, n, nil
}

func validName(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
		if !ok {
			return false
		}
	}
	return true
}
