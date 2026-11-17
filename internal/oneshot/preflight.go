package oneshot

import (
	"context"
	"fmt"
	"strings"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/skillset"
)

// RepoCheck is what CheckRepo found. A field marked by its OK flag is valid
// only when the flag is set; Problems lists every check that failed.
type RepoCheck struct {
	Set      skillset.Set // when the set loaded, also if it is unusable
	SetOK    bool
	Origin   string
	OriginOK bool
	Problems []string
}

// CheckRepo checks what a review of the configured repository name needs,
// without touching GitHub: the skills load, have rules and run no scripts,
// and local_dir is a clone of the repository. Every check runs, so that one
// call shows every problem.
func CheckRepo(ctx context.Context, cfg config.Config, name string, r config.Repo, skills []string) RepoCheck {
	var c RepoCheck
	fail := func(format string, a ...any) { c.Problems = append(c.Problems, fmt.Sprintf(format, a...)) }
	if lib, err := skillset.Load(cfg.Review.SkillsDir); err != nil {
		fail("skills: %v", err)
	} else if c.Set, err = lib.Set(skills); err != nil {
		fail("skills: %v", err)
	} else if err := CheckSkills(c.Set); err != nil {
		fail("skills: %v", err)
	} else if _, err := reviewer.Schema(c.Set); err != nil {
		fail("skills: %v", err)
	} else {
		c.SetOK = true
	}
	if origin, err := checkout.Origin(ctx, r.LocalDir); err != nil {
		fail("local_dir: %v", err)
	} else if !strings.EqualFold(origin, name) {
		fail("local_dir: %s has origin %s, not %s", r.LocalDir, origin, name)
	} else {
		c.Origin, c.OriginOK = origin, true
	}
	return c
}

// CLICheck is what CheckCLI found.
type CLICheck struct {
	Version   string // as the CLI printed it, also when out of range
	VersionOK bool
	Account   claude.Account
	AccountOK bool
	Problems  []string
}

// CheckCLI checks the CLI a review runs: its version is within
// min_version..max_version, and the login in config_dir belongs to
// expect_org. Both checks run.
func CheckCLI(ctx context.Context, cl config.Claude) CLICheck {
	var c CLICheck
	fail := func(format string, a ...any) { c.Problems = append(c.Problems, fmt.Sprintf(format, a...)) }
	env := claude.Env(cl.ConfigDir, nil)
	var err error
	if c.Version, err = claude.Version(ctx, cl.Bin, env); err != nil {
		fail("claude: %v", err)
	} else if config.CompareVersions(c.Version, cl.MinVersion) < 0 || config.CompareVersions(c.Version, cl.MaxVersion) > 0 {
		fail("claude: version %s is outside review.claude %s..%s", c.Version, cl.MinVersion, cl.MaxVersion)
	} else {
		c.VersionOK = true
	}
	if acct, err := claude.AuthStatus(ctx, cl.Bin, env); err != nil {
		fail("claude: login in %s: %v", cl.ConfigDir, err)
	} else if acct.OrgName != cl.ExpectOrg {
		fail("claude: the login in %s belongs to %q, not review.claude.expect_org %q", cl.ConfigDir, acct.OrgName, cl.ExpectOrg)
	} else {
		c.Account, c.AccountOK = acct, true
	}
	return c
}
