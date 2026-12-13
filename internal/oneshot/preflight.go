package oneshot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/session"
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
// without touching GitHub: the skills load and have rules, review.claude
// allows the tools they ask for, and local_dir is a clone of the repository.
// Every check runs, so that one call shows every problem.
func CheckRepo(ctx context.Context, cfg config.Config, name string, r config.Repo, skills []string) RepoCheck {
	var c RepoCheck
	fail := func(format string, a ...any) { c.Problems = append(c.Problems, fmt.Sprintf(format, a...)) }
	if lib, err := skillset.Load(cfg.Review.SkillsDir); err != nil {
		fail("skills: %v", err)
	} else if c.Set, err = lib.Set(skills); err != nil {
		fail("skills: %v", err)
	} else if _, err := BuildTools(c.Set, claudeOf(cfg)); err != nil {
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

// CheckHost checks what a review needs of this machine besides the CLI:
// the shell the reviewer's Bash runs in, and a state directory whose path
// the hook command and the tool rules can hold as one plain word.
func CheckHost(stateDir string) []string {
	var problems []string
	if info, err := os.Stat("/bin/zsh"); err != nil || info.IsDir() {
		problems = append(problems, "/bin/zsh is missing: the reviewer's Bash runs in zsh, with ZDOTDIR set so that no user configuration applies")
	}
	if real, err := filepath.EvalSymlinks(stateDir); err != nil {
		problems = append(problems, fmt.Sprintf("state directory: %v", err))
	} else if !session.PlainPath.MatchString(real) {
		problems = append(problems, fmt.Sprintf("the state directory %s has a character other than letters, digits and _@%%+=:,./-", real))
	}
	return problems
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
// min_version..max_version, and the login in config_dir (the CLI's default
// one when unset) belongs to expect_org. Both checks run.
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
		fail("claude: login in %s: %v", LoginDir(cl.ConfigDir), err)
	} else if acct.OrgName != cl.ExpectOrg {
		fail("claude: the login in %s belongs to %q, not review.claude.expect_org %q", LoginDir(cl.ConfigDir), acct.OrgName, cl.ExpectOrg)
	} else {
		c.Account, c.AccountOK = acct, true
	}
	return c
}

// LoginDir names the CLI configuration a review's login is read from, for
// messages: config_dir, or the CLI's default one.
func LoginDir(configDir string) string {
	if configDir == "" {
		return "the CLI's default configuration"
	}
	return configDir
}

// claudeOf is the review.claude section, empty when there is none: then no
// skill may ask for a tool.
func claudeOf(cfg config.Config) config.Claude {
	if cfg.Review.Claude == nil {
		return config.Claude{}
	}
	return *cfg.Review.Claude
}
