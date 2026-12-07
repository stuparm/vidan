// Package outbound holds the rule for every text vidan writes outside the
// machine (a chat post, a pull request, a commit, a comment): it never names
// vidan. What vidan does stays its user's work, in the user's words.
package outbound

import (
	"strings"
	"unicode"
)

// SelfName is vidan's own name, never written outside the machine.
const SelfName = "vidan"

// Forbidden reports the first of vidan's own name and words that s holds,
// ignoring case and invisible formatting characters (such as a zero-width
// space between two letters). Blank words are ignored.
func Forbidden(s string, words ...string) (string, bool) {
	plain := strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s))
	for _, w := range append([]string{SelfName}, words...) {
		if w := strings.ToLower(strings.TrimSpace(w)); w != "" && strings.Contains(plain, w) {
			return w, true
		}
	}
	return "", false
}
