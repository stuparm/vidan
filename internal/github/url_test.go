package github

import "testing"

func TestParsePullURL(t *testing.T) {
	good := map[string]struct {
		repo string
		n    int
	}{
		"https://github.com/acme/api/pull/123":              {"acme/api", 123},
		"https://github.com/acme/api/pull/123/":             {"acme/api", 123},
		"https://github.com/acme/api/pull/123/files":        {"acme/api", 123},
		"https://github.com/acme/api/pull/123/commits/":     {"acme/api", 123},
		"https://github.com/acme/api/pull/123/checks":       {"acme/api", 123},
		"https://github.com/acme/api/pull/123/changes":      {"acme/api", 123},
		"https://github.com/acme/api/pull/123?w=1#diff-abc": {"acme/api", 123},
		"https://GitHub.com/Acme/My-Repo.go/pull/7":         {"Acme/My-Repo.go", 7},
		"  https://github.com/acme/api/pull/123  ":          {"acme/api", 123},
		"https://github.com/acme/api_v2/pull/999999999":     {"acme/api_v2", 999999999},
	}
	for raw, want := range good {
		repo, n, err := ParsePullURL(raw)
		if err != nil || repo != want.repo || n != want.n {
			t.Errorf("ParsePullURL(%q) = %q, %d, %v; want %q, %d", raw, repo, n, err, want.repo, want.n)
		}
	}
	bad := []string{
		"",
		"github.com/acme/api/pull/1",
		"http://github.com/acme/api/pull/1",
		"https://api.github.com/repos/acme/api/pulls/1",
		"https://gitlab.com/acme/api/pull/1",
		"https://github.com.evil.example/acme/api/pull/1",
		"https://user@github.com/acme/api/pull/1",
		"https://github.com:8443/acme/api/pull/1",
		"https://github.com/acme/api/issues/1",
		"https://github.com/acme/api/pull/",
		"https://github.com/acme/api/pull/0",
		"https://github.com/acme/api/pull/012",
		"https://github.com/acme/api/pull/-1",
		"https://github.com/acme/api/pull/1e3",
		"https://github.com/acme/api/pull/1234567890",
		"https://github.com/acme/api/pull/1/files/x",
		"https://github.com/acme/api/pull/1/blame",
		"https://github.com/acme/pull/1",
		"https://github.com/acme//api/pull/1",
		"https://github.com/acme/../pull/1",
		"https://github.com/acme/a%2Fb/pull/1",
		"https://github.com/ac me/api/pull/1",
	}
	for _, raw := range bad {
		if repo, n, err := ParsePullURL(raw); err == nil {
			t.Errorf("ParsePullURL(%q) = %q, %d; want an error", raw, repo, n)
		}
	}
}
