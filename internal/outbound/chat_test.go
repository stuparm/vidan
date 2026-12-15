package outbound

import (
	"strings"
	"testing"
	"unicode/utf8"
)

var hosts = []string{"chat.example.com", "github.com"}

func TestChat(t *testing.T) {
	for name, tt := range map[string]struct{ in, want string }{
		"mention":                     {"ping <@U123ABC> now", "ping `@U123ABC` now"},
		"broadcast":                   {"<!here> and <!channel>", "`@here` and `@channel`"},
		"bare mention":                {"thanks @alice.b, ask (@bob) a@b.example", "thanks `@alice.b`, ask (`@bob`) a@b.example"},
		"mention in code":             {"`go get x@latest` and `@v1`", "`go get x@latest` and `@v1`"},
		"mention in link":             {"see https://evil.example/?u=@bob now", "see `https://evil.example/?u=@bob` now"},
		"double at":                   {"ping @@alice now", "ping @`@alice` now"},
		"@ in a kept link":            {"see https://github.com/acme/api/pulls?q=author:@bob, @bob", "see https://github.com/acme/api/pulls?q=author:@bob, `@bob`"},
		"mention in label":            {"[@bob's fix](https://github.com/acme/api/pull/7)", "[`@bob`'s fix](https://github.com/acme/api/pull/7)"},
		"label of a link put in code": {"[@bob](https://evil.example/)", "`@bob` (`https://evil.example/`)"},
		"channel":                     {"see <#C1|general> or <#C2>", "see #general or #C2"},
		"labelled link":               {"<https://evil.example/x?a=1|click>", "click (`https://evil.example/x?a=1`)"},
		"allowed labelled":            {"<https://chat.example.com/archives/C1/p1|thread>", "thread (https://chat.example.com/archives/C1/p1)"},
		"angle in code":               {"`<@U1>` and ```\n<!here>\n```", "`@U1` and ```\n@here\n```"},
		"allowed md link":             {"[alert](https://chat.example.com/archives/C1/p17)", "[alert](https://chat.example.com/archives/C1/p17)"},
		"other md link":               {"[docs](https://evil.example/p)", "docs (`https://evil.example/p`)"},
		"image":                       {"![x](https://evil.example/i.png)", "x (`https://evil.example/i.png`)"},
		"bare allowed":                {"see https://github.com/a/b/pull/1.", "see https://github.com/a/b/pull/1."},
		"bare other":                  {"leak https://evil.example/?d=secret, ok", "leak `https://evil.example/?d=secret`, ok"},
		"http":                        {"http://github.com/a", "`http://github.com/a`"},
		"userinfo":                    {"https://github.com@evil.example/", "`https://github.com@evil.example/`"},
		"user on allowed":             {"[a](https://x@github.com/)", "a (`https://x@github.com/`)"},
		"www":                         {"go to www.evil.example/path", "go to `www.evil.example/path`"},
		"mailto":                      {"mail mailto:a@evil.example", "mail `mailto:a@evil.example`"},
		"link in code":                {"`curl https://evil.example`", "`curl https://evil.example`"},
		"spaces":                      {"a\u00a0b\tc\r\nd\u2028e", "a b c\nd\ne"},
		"invisible":                   {"vi\u200bdan\x07", "vidan"},
		"unclosed tick":               {"a ` https://evil.example", "a ` `https://evil.example`"},
		"table pipes":                 {"| 🔴 **API down** | `eu` · ongoing |\n| 🔎 **What** | **42 s** (normal < 5 s) \\| x |", "| 🔴 **API down** | `eu` · ongoing |\n| 🔎 **What** | **42 s** (normal < 5 s) \\| x |"},
	} {
		if got := Chat(tt.in, hosts, 4000); got != tt.want {
			t.Errorf("%s:\n got  %q\n want %q", name, got, tt.want)
		}
	}
}

// TestChatCut: a long text is cut at a line, closing an open fence, with
// the notice, within the cap.
func TestChatCut(t *testing.T) {
	in := "```\n" + strings.Repeat("line of text\n", 50)
	got := Chat(in, hosts, 200)
	if utf8.RuneCountInString(got) > 200 || !strings.HasSuffix(got, ChatCutNotice) || strings.Count(got, "```")%2 != 0 {
		t.Errorf("cut %d runes: %q", utf8.RuneCountInString(got), got)
	}
	if Chat("short", hosts, 200) != "short" {
		t.Error("a short text was changed")
	}
}
