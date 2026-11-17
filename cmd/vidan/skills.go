package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/skillset"
)

// runSkills prints the skills each reviewed repository is reviewed with, or
// with -print the exact text one repository's reviewer gets. It reads only the
// configuration and the skills.
func runSkills(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("skills", flag.ContinueOnError)
	repoFlag := flags.String("repo", "", "only this repository, as owner/name")
	printText := flags.Bool("print", false, "print the exact text the reviewer gets for -repo")
	if err := flags.Parse(args); err != nil {
		return err
	}
	cfgPath, err := config.Path()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}

	repos := reviewedRepos(cfg)
	if *repoFlag != "" {
		i := -1
		for j, r := range repos {
			if strings.EqualFold(r.Name, *repoFlag) {
				i = j
			}
		}
		if i < 0 {
			return fmt.Errorf("%s is not a repository with a review section in %s", *repoFlag, cfgPath)
		}
		repos = repos[i : i+1]
	}
	if *printText && len(repos) != 1 {
		return errors.New("-print needs -repo: name the repository whose skills to print")
	}
	if len(repos) == 0 {
		fmt.Fprintln(out, "No repository has a review section in the configuration.")
		// The configuration needs no skills directory then.
		if cfg.Review.SkillsDir == "" {
			return nil
		}
	}
	lib, err := skillset.Load(cfg.Review.SkillsDir)
	if err != nil {
		return err
	}
	if *printText {
		set, err := lib.Set(repos[0].Skills)
		if err != nil {
			return fmt.Errorf("%s: %w", repos[0].Name, err)
		}
		_, err = io.WriteString(out, set.Text)
		return err
	}
	return printSkills(out, lib, repos)
}

// repoSkills is a reviewed repository and the skills it lists.
type repoSkills struct {
	Name   string
	Skills []string
}

// reviewedRepos returns the repositories with a review section, sorted.
func reviewedRepos(cfg config.Config) []repoSkills {
	var repos []repoSkills
	for _, name := range cfg.GitHub.RepoNames() {
		if r := cfg.GitHub.Repos[name].Review; r != nil {
			repos = append(repos, repoSkills{Name: name, Skills: r.Skills})
		}
	}
	return repos
}

// printSkills prints each repository's skills and set, then the skills no
// repository uses. It returns every problem: a set that cannot be built, and
// a broken skill even when no repository lists it.
func printSkills(out io.Writer, lib skillset.Library, repos []repoSkills) error {
	fmt.Fprintln(out, "skills dir:", lib.Dir)
	var errs []error
	used := make(map[string]bool)
	if len(repos) > 0 {
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "\nREPO\tSKILL\tSHA\tRULES\tSIZE\tFILES\tTOOLS")
		for _, r := range repos {
			repo := r.Name
			for _, name := range r.Skills {
				used[name] = true
				s, ok := lib.Skill(name)
				switch {
				case !ok:
					fmt.Fprintf(w, "%s\t%s\tmissing\t\t\t\t\n", repo, name)
				case s.Err != nil:
					fmt.Fprintf(w, "%s\t%s\tbroken\t\t\t\t\n", repo, name)
				default:
					fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n", repo, name, s.SHA[:8], len(s.Rules), size(len(s.Raw)), files(s), tools(s))
				}
				repo = ""
			}
			set, err := lib.Set(r.Skills)
			if err != nil {
				fmt.Fprintf(w, "\tno set: see the errors\t\t\t\t\t\n")
				errs = append(errs, fmt.Errorf("%s: %w", r.Name, err))
				continue
			}
			fmt.Fprintf(w, "\tset %s\t\t\t%s\t\t\n", set.Hash[:8], size(len(set.Text)))
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}

	var unused, broken []string
	for _, s := range lib.Skills() {
		if used[s.Name] {
			continue
		}
		unused = append(unused, s.Name)
		if s.Err != nil {
			broken = append(broken, s.Name)
			errs = append(errs, s.Err)
		}
	}
	if len(unused) > 0 {
		fmt.Fprintln(out, "\nnot used by any repository:", strings.Join(unused, ", "))
	}
	if len(broken) > 0 {
		fmt.Fprintln(out, "broken, not used:", strings.Join(broken, ", "))
	}
	return errors.Join(errs...)
}

// skillSets builds the skill set of every reviewed repository; the daemon
// refuses to start without all of them. Without a reviewed repository it
// reads no skills.
func skillSets(cfg config.Config) (map[string]skillset.Set, error) {
	sets := make(map[string]skillset.Set)
	repos := reviewedRepos(cfg)
	if len(repos) == 0 {
		return sets, nil
	}
	lib, err := skillset.Load(cfg.Review.SkillsDir)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, r := range repos {
		set, err := lib.Set(r.Skills)
		if err != nil {
			errs = append(errs, fmt.Errorf("github.repos[%s].review.skills: %w", r.Name, err))
			continue
		}
		sets[r.Name] = set
	}
	return sets, errors.Join(errs...)
}

// tools lists the MCP tools a skill asks for, and whether it has scripts
// (Bash), "-" for neither.
func tools(s skillset.Skill) string {
	var out []string
	for _, f := range s.Files {
		if strings.HasPrefix(f.Path, "scripts/") && strings.HasSuffix(f.Path, ".py") {
			out = append(out, "scripts")
			break
		}
	}
	out = append(out, s.Tools...)
	if len(out) == 0 {
		return "-"
	}
	return strings.Join(out, " ")
}

// files says how many helper files a skill has and their size, "-" for none.
func files(s skillset.Skill) string {
	if len(s.Files) == 0 {
		return "-"
	}
	return fmt.Sprintf("%d, %s", len(s.Files), size(int(s.FilesSize())))
}

// size writes a byte count the way people read it: 812 B, 6.2 KB.
func size(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f KB", float64(n)/1024)
}
