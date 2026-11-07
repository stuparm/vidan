// Package config loads vidan's configuration file and resolves where vidan
// keeps its files.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is vidan's configuration file.
type Config struct {
	GitHub GitHub `yaml:"github"`
}

// GitHub configures how vidan finds pull requests.
type GitHub struct {
	// Discover lists GitHub search queries. Every pull request they return is
	// recorded, e.g. "is:pr is:open user-review-requested:@me".
	Discover []string `yaml:"discover"`
	// DiscoverEvery is how often the queries run.
	DiscoverEvery time.Duration `yaml:"discover_every"`
}

const (
	defaultDiscoverEvery = 5 * time.Minute
	// GitHub search allows 30 requests per minute.
	minDiscoverEvery = time.Minute
)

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
	if err := c.validate(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

func (c Config) validate() error {
	var errs []error
	if len(c.GitHub.Discover) == 0 {
		errs = append(errs, errors.New("github.discover lists no queries"))
	}
	for i, q := range c.GitHub.Discover {
		if strings.TrimSpace(q) == "" {
			errs = append(errs, fmt.Errorf("github.discover[%d] is empty", i))
		}
	}
	if c.GitHub.DiscoverEvery < minDiscoverEvery {
		errs = append(errs, fmt.Errorf("github.discover_every %s is below %s", c.GitHub.DiscoverEvery, minDiscoverEvery))
	}
	return errors.Join(errs...)
}
