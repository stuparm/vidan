// Package config loads vidan's configuration file and resolves where vidan
// keeps its files.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is vidan's configuration file.
type Config struct {
	GitHub GitHub `yaml:"github"`
}

// GitHub configures how vidan finds and follows pull requests.
type GitHub struct {
	// Repos are the repositories vidan watches, keyed "owner/name". Pull
	// requests of other repositories are neither discovered nor tracked.
	Repos map[string]Repo `yaml:"repos"`
	// Discover is the top-level query list that Repos replaced. It is read
	// only to tell where its queries go now.
	Discover yaml.Node `yaml:"discover"`
	// DiscoverEvery is how often the queries run.
	DiscoverEvery time.Duration `yaml:"discover_every"`
	// TrackEvery is how often the timelines of open pull requests are read.
	TrackEvery time.Duration `yaml:"track_every"`
}

// Repo configures one watched repository.
type Repo struct {
	// Discover lists GitHub search queries, e.g. "is:pr is:open
	// user-review-requested:@me". vidan adds the repository's repo: qualifier
	// to each, and records every pull request they return.
	Discover []string `yaml:"discover"`
}

// RepoNames returns the names of the watched repositories, sorted.
func (g GitHub) RepoNames() []string {
	names := make([]string, 0, len(g.Repos))
	for name := range g.Repos {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Queries returns how many search queries a discovery pass runs.
func (g GitHub) Queries() int {
	n := 0
	for _, r := range g.Repos {
		n += len(r.Discover)
	}
	return n
}

const (
	defaultDiscoverEvery = 5 * time.Minute
	// GitHub search allows 30 requests per minute.
	minDiscoverEvery = time.Minute
	// One discovery pass makes one search request per query. With passes at
	// least minDiscoverEvery apart, this keeps a pass within the search limit;
	// a pass that hits the limit stops, and the next one starts again from the
	// first query, so queries past the limit would never run.
	maxQueries = 30

	defaultTrackEvery = time.Minute
	// Every tracking pass is charged against the GraphQL budget.
	minTrackEvery = 30 * time.Second
)

// repoName matches "owner/name" with the characters GitHub allows in both.
var repoName = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

// scopeQualifiers are search qualifiers that pick repositories. vidan adds
// repo: itself, so a query must not carry its own.
var scopeQualifiers = []string{"repo:", "org:", "user:"}

// Load reads and validates the configuration file at path. Unknown keys are
// errors, so that a typo does not silently fall back to a default.
func Load(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	defer f.Close()

	var c Config
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	if c.GitHub.DiscoverEvery == 0 {
		c.GitHub.DiscoverEvery = defaultDiscoverEvery
	}
	if c.GitHub.TrackEvery == 0 {
		c.GitHub.TrackEvery = defaultTrackEvery
	}
	if err := c.validate(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

func (c Config) validate() error {
	g := c.GitHub
	var errs []error
	switch {
	case g.Discover.Kind != 0:
		errs = append(errs, fmt.Errorf("line %d: github.discover was removed: list the queries under github.repos.<owner/name>.discover (see examples/vidan.yaml)", g.Discover.Line))
	case len(g.Repos) == 0:
		errs = append(errs, errors.New("github.repos lists no repositories"))
	}

	seen := make(map[string]string) // lower-case name → name as written
	for _, name := range g.RepoNames() {
		if !repoName.MatchString(name) {
			errs = append(errs, fmt.Errorf("github.repos: %q is not owner/name", name))
		}
		if other, dup := seen[strings.ToLower(name)]; dup {
			errs = append(errs, fmt.Errorf("github.repos lists %q and %q, the same repository", other, name))
		}
		seen[strings.ToLower(name)] = name

		queries := g.Repos[name].Discover
		if len(queries) == 0 {
			errs = append(errs, fmt.Errorf("github.repos[%s].discover lists no queries", name))
		}
		for i, q := range queries {
			if strings.TrimSpace(q) == "" {
				errs = append(errs, fmt.Errorf("github.repos[%s].discover[%d] is empty", name, i))
			} else if qualifier := scopeQualifier(q); qualifier != "" {
				errs = append(errs, fmt.Errorf("github.repos[%s].discover[%d] has its own %s qualifier; vidan adds repo:%s itself", name, i, qualifier, name))
			}
		}
	}
	if n := g.Queries(); n > maxQueries {
		errs = append(errs, fmt.Errorf("github.repos has %d queries; GitHub search allows %d per minute, so at most %d", n, maxQueries, maxQueries))
	}

	if g.DiscoverEvery < minDiscoverEvery {
		errs = append(errs, fmt.Errorf("github.discover_every %s is below %s", g.DiscoverEvery, minDiscoverEvery))
	}
	if g.TrackEvery < minTrackEvery {
		errs = append(errs, fmt.Errorf("github.track_every %s is below %s", g.TrackEvery, minTrackEvery))
	}
	return errors.Join(errs...)
}

// scopeQualifier returns the first qualifier of query that picks
// repositories, such as "repo:", or "" if it has none. A leading "-"
// (exclusion) counts too.
func scopeQualifier(query string) string {
	for _, term := range strings.Fields(query) {
		term = strings.ToLower(strings.TrimPrefix(term, "-"))
		for _, q := range scopeQualifiers {
			if strings.HasPrefix(term, q) {
				return q
			}
		}
	}
	return ""
}
