package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/oneshot"
	"github.com/stuparm/vidan/internal/skillset"
	"github.com/stuparm/vidan/skills"
	"go.yaml.in/yaml/v3"
)

// starterSkill is the skill vidan init installs and the written configuration
// reviews with.
const starterSkill = "review-general"

// initQuery is the search the written configuration watches.
const initQuery = "is:pr is:open user-review-requested:@me"

// initOptions are what vidan init works with; tests set the API and the CLI.
type initOptions struct {
	Clone     string // the local clone, absolute
	SkillsDir string // absolute
	Force     bool
	APIURL    string
	ClaudeBin string // "" looks claude up on PATH
	Now       time.Time
}

func runInit(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	clone := flags.String("clone", ".", "the local clone of the repository to watch: the top of its work tree")
	skillsDir := flags.String("skills", "~/vidan-skills", "the skills directory; "+starterSkill+" is added to it when missing")
	force := flags.Bool("force", false, "replace an existing configuration; the old one is kept as a backup")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("vidan init takes no arguments, only flags (vidan init -h)")
	}
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	o := initOptions{Force: *force, APIURL: github.DefaultAPIURL, Now: time.Now()}
	if o.Clone, err = config.ResolvePath(*clone, wd); err != nil {
		return fmt.Errorf("--clone: %w", err)
	}
	if o.SkillsDir, err = config.ResolvePath(*skillsDir, wd); err != nil {
		return fmt.Errorf("--skills: %w", err)
	}
	return initVidan(ctx, o, out)
}

// initVidan writes a first configuration for the repository of o.Clone, and
// the starter skill, after checking what vidan needs. The configuration
// watches and queues (reviewer noop); it has a claude section, for vidan
// review and for reviewer claude, only when the CLI and its login are found.
// A check that fails is printed with its fix, and the run returns an error,
// but the configuration is written as long as it loads.
func initVidan(ctx context.Context, o initOptions, out io.Writer) error {
	repo, err := checkout.Origin(ctx, o.Clone)
	if err != nil {
		return err
	}
	cfgPath, err := config.Path()
	if err != nil {
		return err
	}
	_, statErr := os.Stat(cfgPath)
	exists := statErr == nil
	switch {
	case exists && !o.Force:
		return fmt.Errorf("%s exists: edit it, or run vidan init --force to replace it (the old one is kept as a backup)", cfgPath)
	case statErr != nil && !errors.Is(statErr, fs.ErrNotExist):
		return statErr
	}

	fmt.Fprintf(out, "vidan init: %s, cloned in %s\n\n", repo, o.Clone)
	var failed int
	report := func(ok bool, what string, fix ...string) {
		mark := "ok  "
		if !ok {
			mark = "FAIL"
			failed++
		}
		fmt.Fprintf(out, "  %s  %s\n", mark, what)
		for _, line := range fix {
			fmt.Fprintf(out, "        %s\n", line)
		}
	}
	note := func(what string, lines ...string) {
		fmt.Fprintf(out, "  --    %s\n", what)
		for _, line := range lines {
			fmt.Fprintf(out, "        %s\n", line)
		}
	}

	checkGitHub(ctx, o, repo, report)
	cl := detectClaude(ctx, o, report, note)

	if err := installStarter(o.SkillsDir, report); err != nil {
		return err
	}

	text, err := renderInitConfig(initConfig{
		Date: o.Now.UTC().Format("2006-01-02"), Repo: repo, Query: initQuery, Clone: o.Clone,
		Skills: o.SkillsDir, Claude: cl,
	})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return err
	}
	// Written next to the final file, whose directory Load resolves paths
	// against, then renamed over it.
	tmp, err := os.CreateTemp(filepath.Dir(cfgPath), ".vidan.yaml.init-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(text); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	cfg, err := config.Load(tmp.Name())
	if err != nil {
		return fmt.Errorf("vidan init wrote a configuration that does not load (a bug in vidan): %w", err)
	}
	if _, err := skillSets(cfg); err != nil {
		return fmt.Errorf("vidan init: the skills do not load: %w", err)
	}
	if cfg.Review.Claude != nil {
		var problems []string
		problems = append(problems, oneshot.CheckRepo(ctx, cfg, repo, cfg.GitHub.Repos[repo], cfg.GitHub.Repos[repo].Review.Skills).Problems...)
		problems = append(problems, oneshot.CheckCLI(ctx, *cfg.Review.Claude).Problems...)
		if stateDir, err := config.StateDir(); err != nil {
			problems = append(problems, err.Error())
		} else {
			problems = append(problems, oneshot.CheckHost(stateDir)...)
		}
		report(len(problems) == 0, "a review can run: the clone, the skills, the CLI and this machine", problems...)
	}
	if exists {
		backup := cfgPath + ".bak-" + o.Now.UTC().Format("20060102T150405Z")
		old, err := os.ReadFile(cfgPath)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("keeping the old configuration: %w", err)
		}
		if _, err := f.Write(old); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		fmt.Fprintf(out, "  ok    the old configuration is kept in %s\n", backup)
	}
	if err := os.Rename(tmp.Name(), cfgPath); err != nil {
		return err
	}
	report(true, "configuration written to "+cfgPath)

	fmt.Fprintln(out, "\nNext:")
	fmt.Fprintln(out, "  vidan run --once     one discovery and one tracking pass (reviewer noop spends nothing)")
	fmt.Fprintln(out, "  vidan queue          what waits for a review")
	if cl != nil {
		fmt.Fprintf(out, "  vidan review --dry-run https://github.com/%s/pull/<number>\n", repo)
		fmt.Fprintln(out, "                       checks a review of one pull request, runs nothing; without --dry-run it reviews")
		fmt.Fprintf(out, "  set review.reviewer to claude in %s to review what waits, then vidan run\n", cfgPath)
	} else {
		fmt.Fprintln(out, "  vidan run            keep watching; reviews need the Claude Code CLI (see above), then vidan init --force")
	}
	if failed > 0 {
		return fmt.Errorf("vidan init: %d check(s) failed; fix them as shown above", failed)
	}
	return nil
}

// checkGitHub checks the token, its account and that it can search the
// repository.
func checkGitHub(ctx context.Context, o initOptions, repo string, report func(bool, string, ...string)) {
	token, err := github.Token(ctx)
	if err != nil {
		report(false, "GitHub: no token", err.Error(), "log in with the GitHub CLI (gh auth login), or set GITHUB_TOKEN")
		return
	}
	gh := github.NewClient(o.APIURL, token, "vidan/"+version)
	v, err := gh.Viewer(ctx)
	if err != nil {
		report(false, "GitHub: the token does not work", err.Error())
		return
	}
	if _, err := gh.SearchPullRequests(ctx, initQuery+" repo:"+repo); err != nil {
		var apiErr *github.APIError
		if errors.As(err, &apiErr) && apiErr.Status == 422 {
			report(false, fmt.Sprintf("GitHub: %s cannot search %s", v.Login, repo),
				"the token cannot see this repository: check its owner and name, and the token's access")
		} else {
			report(false, "GitHub: searching "+repo+" failed", err.Error())
		}
		return
	}
	report(true, fmt.Sprintf("GitHub: logged in as %s, can search %s", v.Login, repo))
}

// detectClaude finds the Claude Code CLI and its login the way vidan runs it:
// with CLAUDE_CONFIG_DIR set. It returns the claude section to write, or nil
// when the CLI or a login is missing; that is not a failure, since vidan
// watches without it.
func detectClaude(ctx context.Context, o initOptions, report func(bool, string, ...string), note func(string, ...string)) *config.Claude {
	bin := o.ClaudeBin
	if bin == "" {
		found, err := exec.LookPath("claude")
		if err != nil {
			note("Claude Code: the claude CLI is not on PATH, so the configuration only watches",
				"install it (https://claude.com/claude-code), log in, then run vidan init --force")
			return nil
		}
		bin = found
	}
	// The path as found, not its target: an update replaces the target.
	bin, err := filepath.Abs(bin)
	if err != nil {
		note("Claude Code: " + err.Error())
		return nil
	}
	configDir := os.Getenv("CLAUDE_CONFIG_DIR")
	if configDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			note("Claude Code: " + err.Error())
			return nil
		}
		configDir = filepath.Join(home, ".claude")
	}
	env := claude.Env(configDir, nil)
	ver, err := claude.Version(ctx, bin, env)
	if err != nil || !config.ValidVersion(ver) {
		note(fmt.Sprintf("Claude Code: %s did not print a version vidan can pin (%q, %v), so the configuration only watches", bin, ver, err))
		return nil
	}
	acct, err := claude.AuthStatus(ctx, bin, env)
	if err != nil {
		note(fmt.Sprintf("Claude Code: %s %s finds no login in %s, so the configuration only watches", bin, ver, configDir),
			"vidan runs the CLI with CLAUDE_CONFIG_DIR set to that directory, and needs a login made for it:",
			"  CLAUDE_CONFIG_DIR="+configDir+" claude auth status   shows what vidan sees",
			"  CLAUDE_CONFIG_DIR="+configDir+" claude auth login    logs in for it",
			"then run vidan init --force")
		return nil
	}
	if strings.TrimSpace(acct.OrgName) == "" {
		note("Claude Code: the login in "+configDir+" names no organization, which review.claude.expect_org needs; the configuration only watches",
			"add a claude section by hand (see examples/vidan.yaml)")
		return nil
	}
	report(true, fmt.Sprintf("Claude Code: %s at %s, logged in for %s in %s", ver, bin, acct.OrgName, configDir),
		"vidan runs only this CLI version (review.claude.min_version..max_version): raise max_version after the CLI updates")
	return &config.Claude{
		Bin: bin, MinVersion: ver, MaxVersion: ver, ConfigDir: configDir, ExpectOrg: acct.OrgName,
	}
}

// installStarter makes sure dir holds the starter skill: it creates dir if
// missing and adds the skill if dir has none by that name. A skill already
// there is kept as it is; one vidan cannot read is an error.
func installStarter(dir string, report func(bool, string, ...string)) error {
	switch info, err := os.Stat(dir); {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("--skills %s is not a directory", dir)
	}
	lib, err := skillset.Load(dir)
	if err != nil {
		return err
	}
	if s, ok := lib.Skill(starterSkill); ok {
		if s.Err != nil {
			return fmt.Errorf("%s has %s, but vidan cannot use it: %w", dir, starterSkill, s.Err)
		}
		report(true, fmt.Sprintf("skills: %s is in %s, kept as it is", starterSkill, dir))
		return nil
	}
	target := filepath.Join(dir, starterSkill)
	if _, err := os.Lstat(target); err == nil {
		return fmt.Errorf("%s exists but is not a skill directory", target)
	}
	err = fs.WalkDir(skills.Starter, starterSkill, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, filepath.FromSlash(p))
		if d.IsDir() {
			return os.Mkdir(dst, 0o755)
		}
		b, err := skills.Starter.ReadFile(p)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		if _, err := f.Write(b); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	})
	if err != nil {
		return fmt.Errorf("installing %s in %s: %w", starterSkill, dir, err)
	}
	report(true, fmt.Sprintf("skills: %s added to %s; make it yours (docs/skills.md)", starterSkill, dir))
	return nil
}

// initConfig is what the written configuration is made of.
type initConfig struct {
	Date, Repo, Query, Clone, Skills string
	Claude                           *config.Claude
}

var initTemplate = template.Must(template.New("vidan.yaml").Funcs(template.FuncMap{"q": yamlScalar}).Parse(
	`# vidan configuration, written by vidan init on {{.Date}}.
# Every setting is described in examples/vidan.yaml:
# https://github.com/stuparm/vidan/blob/main/examples/vidan.yaml

github:
  repos:
    {{q .Repo}}:
      # GitHub searches for the pull requests to watch; vidan adds repo:{{.Repo}} itself.
      discover:
        - {{q .Query}}
      review:
        # A pull request waits for a review until one of these has reviewed its head.
        until_reviewed_by: ["@me"]
        skills: [{{q "review-general"}}]
      # The local clone a review checks a pull request out from.
      local_dir: {{q .Clone}}

review:
  # noop watches and queues, and spends nothing. With claude, vidan reviews what
  # waits, at most review_count times per review_interval.
  reviewer: noop
  review_count: 5
  review_interval: 24h
  # Findings below this severity are left out of a review.
  min_severity: P2
  # Your skills: the rules a review checks (docs/skills.md).
  skills_dir: {{q .Skills}}
{{- with .Claude}}
  # The Claude Code CLI a review runs; vidan review <url> uses it too.
  claude:
    bin: {{q .Bin}}
    # vidan runs only CLI versions in this range. After the CLI updates, read its
    # release notes and raise max_version.
    min_version: {{q .MinVersion}}
    max_version: {{q .MaxVersion}}
    config_dir: {{q .ConfigDir}}
    # The organization the login must belong to.
    expect_org: {{q .ExpectOrg}}
    model: opus
    # A review stops at this cost or after this time.
    max_budget_usd: 5
    timeout: 20m
{{- end}}
`))

// renderInitConfig renders the configuration vidan init writes.
func renderInitConfig(c initConfig) ([]byte, error) {
	var b bytes.Buffer
	if err := initTemplate.Execute(&b, c); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// yamlScalar is s as one YAML scalar, quoted when YAML needs it.
func yamlScalar(s string) (string, error) {
	b, err := yaml.Marshal(s)
	if err != nil {
		return "", err
	}
	out := strings.TrimSuffix(string(b), "\n")
	if strings.Contains(out, "\n") {
		return "", fmt.Errorf("%q does not fit on one line", s)
	}
	return out, nil
}
