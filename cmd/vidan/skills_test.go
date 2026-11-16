package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/skillset"
)

func skillMD(name, body string) string {
	return "---\nname: " + name + "\ndescription: d\n---\n" + body
}

// writeFiles writes files (relative path → content) under dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPrintSkills(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"review-general/SKILL.md":   skillMD("review-general", "- [G1] a\n- [G2] b\n"),
		"blast-radius/SKILL.md":     skillMD("blast-radius", "- [B1] our profiler\n- [B2] our metrics\n"),
		"blast-radius/scripts/q.py": "print(1)\n",
		"unused/SKILL.md":           skillMD("unused", ""),
		"draft/SKILL.md":            "# no frontmatter yet\n",
	})
	lib, err := skillset.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = printSkills(&out, lib, []repoSkills{
		{Name: "acme/api", Skills: []string{"review-general", "blast-radius"}},
		{Name: "acme/web", Skills: []string{"review-general", "ghost", "draft"}},
	})
	got := strings.Join(strings.Fields(out.String()), " ")
	set, _ := lib.Set([]string{"review-general", "blast-radius"})
	rg, _ := lib.Skill("review-general")
	for _, want := range []string{
		"skills dir: " + dir,
		"REPO SKILL SHA RULES SIZE FILES",
		"acme/api review-general " + rg.SHA[:8] + " 2",
		" 1, 9 B ",
		"set " + set.Hash[:8],
		"acme/web review-general " + rg.SHA[:8],
		"ghost missing draft broken no set: see the errors",
		"not used by any repository: unused",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(got, "broken, not used") {
		t.Errorf("draft is used, yet listed as unused:\n%s", out.String())
	}
	if err == nil || !strings.Contains(err.Error(), `acme/web: unknown skill "ghost"`) || !strings.Contains(err.Error(), "frontmatter is missing") {
		t.Errorf("printSkills() = %v", err)
	}

	// A broken skill no repository lists is reported too.
	out.Reset()
	err = printSkills(&out, lib, []repoSkills{{Name: "acme/api", Skills: []string{"review-general"}}})
	if !strings.Contains(out.String(), "broken, not used: draft") || err == nil || !strings.Contains(err.Error(), "frontmatter is missing") {
		t.Errorf("printSkills() = %v:\n%s", err, out.String())
	}
}

// writeConfig writes a configuration with the given review section for
// acme/api ("" for none) and review.skills_dir.
func writeConfig(t *testing.T, review, skillsDir string) config.Config {
	t.Helper()
	text := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n"
	if review != "" {
		text += "      review:\n        until_reviewed_by: [\"@me\"]\n        skills: [" + review + "]\n"
	}
	text += "review:\n  review_count: 0\n"
	if skillsDir != "" {
		text += "  skills_dir: " + skillsDir + "\n"
	}
	path := filepath.Join(t.TempDir(), "vidan.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VIDAN_CONFIG", path)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSkillSets(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"general/SKILL.md": skillMD("general", "")})

	// Without a reviewed repository no skills are read, not even a directory.
	sets, err := skillSets(writeConfig(t, "", ""))
	if err != nil || len(sets) != 0 {
		t.Errorf("no reviewed repository: %v, %v", sets, err)
	}
	sets, err = skillSets(writeConfig(t, "general", dir))
	if err != nil || len(sets["acme/api"].Skills) != 1 {
		t.Errorf("a reviewed repository: %v, %v", sets, err)
	}
	if _, err := skillSets(writeConfig(t, "general", filepath.Join(dir, "missing"))); err == nil || !strings.Contains(err.Error(), "review.skills_dir") {
		t.Errorf("a missing directory: %v", err)
	}
	if _, err := skillSets(writeConfig(t, "ghost", dir)); err == nil || !strings.Contains(err.Error(), "github.repos[acme/api].review.skills") {
		t.Errorf("an unknown skill: %v", err)
	}
}

func TestRunSkills(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"general/SKILL.md": skillMD("general", "body\n")})

	writeConfig(t, "general", dir)
	var out bytes.Buffer
	if err := runSkills([]string{"-repo", "ACME/api", "-print"}, &out); err != nil {
		t.Fatal(err)
	}
	if want := `<skill name="general">` + "\n" + skillMD("general", "body\n") + "</skill>\n"; out.String() != want {
		t.Errorf("-print =\n%s\nwant\n%s", out.String(), want)
	}

	// A configuration that only tracks needs no skills directory, but a
	// mistyped -repo or a -print is still an error, not a message.
	writeConfig(t, "", "")
	out.Reset()
	if err := runSkills(nil, &out); err != nil || !strings.Contains(out.String(), "No repository has a review section") {
		t.Errorf("tracking only: %v:\n%s", err, out.String())
	}
	if err := runSkills([]string{"-repo", "acme/typo"}, &out); err == nil {
		t.Error("-repo of an unknown repository: no error")
	}
	if err := runSkills([]string{"-print"}, &out); err == nil || !strings.Contains(err.Error(), "-print needs -repo") {
		t.Errorf("-print without a reviewed repository: %v", err)
	}
}
