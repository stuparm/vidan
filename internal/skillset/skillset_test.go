package skillset

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// skillMD writes a SKILL.md with the given name and body.
func skillMD(name, body string) string {
	return "---\nname: " + name + "\ndescription: Checks " + name + ".\n---\n" + body
}

// skillsDir writes files (relative path → content) into a new directory.
func skillsDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for path, content := range files {
		p := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func mustLoad(t *testing.T, dir string) Library {
	t.Helper()
	lib, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return lib
}

func TestLoadAndSet(t *testing.T) {
	dir := skillsDir(t, map[string]string{
		"general/SKILL.md": skillMD("general", "- [G1] Correctness.\n- [G2] Unintended change.\n"),
		"radius/SKILL.md":  skillMD("radius", "- [B1] Our profiler.\n"),
		"product/SKILL.md": skillMD("product", "The product.\n"),
		"README.md":        "not a skill",
		".git/HEAD":        "ref",
	})
	lib := mustLoad(t, dir)

	var names []string
	for _, s := range lib.Skills() {
		names = append(names, s.Name)
	}
	if got := strings.Join(names, ","); got != "general,product,radius" {
		t.Errorf("skills = %s", got)
	}
	if r, _ := lib.Skill("radius"); r.Description != "Checks radius." || r.Path != filepath.Join(dir, "radius", FileName) {
		t.Errorf("radius = %+v", r)
	}

	set, err := lib.Set([]string{"product", "general", "radius"})
	if err != nil {
		t.Fatal(err)
	}
	want := `<skill name="product">` + "\n" + skillMD("product", "The product.\n") + "</skill>\n" +
		"\n" + `<skill name="general">` + "\n" + skillMD("general", "- [G1] Correctness.\n- [G2] Unintended change.\n") + "</skill>\n" +
		"\n" + `<skill name="radius">` + "\n" + skillMD("radius", "- [B1] Our profiler.\n") + "</skill>\n"
	if set.Text != want {
		t.Errorf("Text =\n%s\nwant\n%s", set.Text, want)
	}
	if len(set.Hash) != 64 {
		t.Errorf("Hash = %q", set.Hash)
	}
	// The order is the configuration's, and part of the hash.
	other, _ := lib.Set([]string{"general", "product", "radius"})
	if other.Hash == set.Hash {
		t.Error("a different order gave the same hash")
	}
	again, _ := mustLoad(t, dir).Set([]string{"product", "general", "radius"})
	if again.Hash != set.Hash {
		t.Error("the same skills gave a different hash")
	}
}

func TestSetErrors(t *testing.T) {
	lib := mustLoad(t, skillsDir(t, map[string]string{"general/SKILL.md": skillMD("general", "")}))
	if _, err := lib.Set([]string{"general"}); err != nil {
		t.Fatal(err)
	}
	_, err := lib.Set([]string{"product"})
	if err == nil || !strings.Contains(err.Error(), `unknown skill "product" (known: general)`) {
		t.Errorf("Set(product) = %v", err)
	}
	if _, err := lib.Set(nil); err == nil {
		t.Error("an empty list made a set")
	}
	if _, err := lib.Set([]string{"general", "general"}); err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Errorf("a duplicate = %v", err)
	}
	// A new, empty directory says so, rather than listing no known skills.
	empty := mustLoad(t, t.TempDir())
	if _, err := empty.Set([]string{"general"}); err == nil || !strings.Contains(err.Error(), empty.Dir+" has no skills yet") {
		t.Errorf("Set in an empty directory = %v", err)
	}
}

func TestLoadDirProblems(t *testing.T) {
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "set review.skills_dir") {
		t.Errorf("no dir: %v", err)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing")); err == nil || !strings.Contains(err.Error(), "review.skills_dir") {
		t.Errorf("missing dir: %v", err)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(file); err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Errorf("a file: %v", err)
	}
}

func TestBrokenSkills(t *testing.T) {
	ok := skillMD("x", "")
	tests := []struct {
		name    string
		files   map[string]string // in the skill's directory "x" unless the path says otherwise
		dir     string
		wantErr string
	}{
		{"no SKILL.md", map[string]string{"x/notes.md": "n"}, "x", "no SKILL.md"},
		{"lowercase file name", map[string]string{"x/skill.md": ok}, "x", "skill.md: vidan reads only SKILL.md"},
		{"extra file", map[string]string{"x/SKILL.md": ok, "x/reference.md": "r"}, "x", "reference.md: vidan reads only SKILL.md"},
		{"extra directory", map[string]string{"x/SKILL.md": ok, "x/scripts/run.sh": "r"}, "x", "scripts: vidan reads only SKILL.md"},
		{"bad directory name", map[string]string{"Bad_Name/SKILL.md": skillMD("Bad_Name", "")}, "Bad_Name", `directory "Bad_Name" is not a skill name`},
		{"no frontmatter", map[string]string{"x/SKILL.md": "# x\n"}, "x", "frontmatter is missing"},
		{"unclosed frontmatter", map[string]string{"x/SKILL.md": "---\nname: x\n"}, "x", "frontmatter is not closed"},
		{"empty frontmatter", map[string]string{"x/SKILL.md": "---\n---\nbody\n"}, "x", "frontmatter is empty"},
		{"name differs", map[string]string{"x/SKILL.md": skillMD("y", "")}, "x", `name "y" differs from the directory name "x"`},
		{"no description", map[string]string{"x/SKILL.md": "---\nname: x\n---\n"}, "x", "description is required"},
		{"long description", map[string]string{"x/SKILL.md": "---\nname: x\ndescription: " + strings.Repeat("d", 1025) + "\n---\n"}, "x", "description is over 1024"},
		{"unknown key", map[string]string{"x/SKILL.md": "---\nname: x\ndescription: d\nversion: 1\n---\n"}, "x", "line 4: field version not found"},
		{"allowed-tools", map[string]string{"x/SKILL.md": "---\nname: x\ndescription: d\nallowed-tools: Bash\n---\n"}, "x", "line 4: allowed-tools: vidan decides the reviewer's tools"},
		{"duplicate rule", map[string]string{"x/SKILL.md": skillMD("x", "- [G1] a\n- [G1] b\n")}, "x", "line 6: rule G1 is already at line 5"},
		{"CRLF", map[string]string{"x/SKILL.md": strings.ReplaceAll(ok, "\n", "\r\n")}, "x", "use LF"},
		{"BOM", map[string]string{"x/SKILL.md": "\uFEFF" + ok}, "x", "byte order mark"},
		{"NUL", map[string]string{"x/SKILL.md": ok + "a\x00b\n"}, "x", "NUL byte"},
		{"not UTF-8", map[string]string{"x/SKILL.md": ok + "\xff\n"}, "x", "not UTF-8"},
		{"skill end tag", map[string]string{"x/SKILL.md": ok + "</skill>\n"}, "x", "would break the skill's boundary"},
		{"skill start tag", map[string]string{"x/SKILL.md": ok + "  <skill name=\"y\">\n"}, "x", "would break the skill's boundary"},
		{"too large", map[string]string{"x/SKILL.md": ok + strings.Repeat("a", MaxSkillSize)}, "x", "over the limit of 65536"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{"general/SKILL.md": skillMD("general", "")}
			for path, content := range tt.files {
				files[path] = content
			}
			lib := mustLoad(t, skillsDir(t, files))
			s, ok := lib.Skill(tt.dir)
			if !ok {
				t.Fatalf("skill %s was not read at all", tt.dir)
			}
			if s.Err == nil || !strings.Contains(s.Err.Error(), tt.wantErr) {
				t.Fatalf("Err = %v, want it to contain %q", s.Err, tt.wantErr)
			}
			if !strings.Contains(s.Err.Error(), filepath.Join(lib.Dir, tt.dir, FileName)) {
				t.Errorf("Err = %v, want the file's path in it", s.Err)
			}
			// A broken skill fails only the sets that list it.
			if _, err := lib.Set([]string{"general"}); err != nil {
				t.Errorf("an unlisted broken skill failed another set: %v", err)
			}
			if _, err := lib.Set([]string{tt.dir}); err == nil || !strings.Contains(err.Error(), "cannot be used") {
				t.Errorf("Set of the broken skill = %v", err)
			}
		})
	}
}

func TestRules(t *testing.T) {
	body := `Intro.

- [G1] Correctness: a bug.
* [G2] Unintended change.
- [PS12] A product rule.
  - [G3] nested: not a rule
- P0 breaks production: prose, not a rule
- HTTP2 frames carry a stream id: prose
- [g4] lowercase: not a rule
- [G5]no space: not a rule
` + "```" + `
- [G6] inside a fence: not a rule
` + "```" + `
- [G7] after the fence.
`
	lib := mustLoad(t, skillsDir(t, map[string]string{"x/SKILL.md": skillMD("x", body)}))
	s, _ := lib.Skill("x")
	if s.Err != nil {
		t.Fatal(s.Err)
	}
	var got []string
	for _, r := range s.Rules {
		got = append(got, r.ID+"@"+string(rune('0'+r.Line/10))+string(rune('0'+r.Line%10)))
	}
	if want := []string{"G1@07", "G2@08", "PS12@09", "G7@18"}; !slices.Equal(got, want) {
		t.Errorf("rules = %v, want %v", got, want)
	}
}

func TestFinalNewlineAdded(t *testing.T) {
	lib := mustLoad(t, skillsDir(t, map[string]string{"x/SKILL.md": strings.TrimSuffix(skillMD("x", "body\n"), "\n")}))
	set, err := lib.Set([]string{"x"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(set.Text, "body\n</skill>\n") {
		t.Errorf("Text = %q", set.Text)
	}
}

func TestSymlinkedSkill(t *testing.T) {
	target := skillsDir(t, map[string]string{"shared/SKILL.md": skillMD("shared", "")})
	local := t.TempDir()
	if err := os.Symlink(filepath.Join(target, "shared"), filepath.Join(local, "shared")); err != nil {
		t.Skip("no symlinks:", err)
	}
	if err := os.Symlink(filepath.Join(target, "gone"), filepath.Join(local, "gone")); err != nil {
		t.Fatal(err)
	}
	lib := mustLoad(t, local)
	if _, err := lib.Set([]string{"shared"}); err != nil {
		t.Errorf("a symlinked skill: %v", err)
	}
	if s, ok := lib.Skill("gone"); !ok || s.Err == nil {
		t.Errorf("a broken link = %+v, want a broken skill, not silence", s)
	}
}

func TestSetSizeLimit(t *testing.T) {
	files := map[string]string{}
	var names []string
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		files[n+"/SKILL.md"] = skillMD(n, strings.Repeat("x", MaxSkillSize-200)+"\n")
		names = append(names, n)
	}
	lib := mustLoad(t, skillsDir(t, files))
	if _, err := lib.Set(names[:3]); err != nil {
		t.Errorf("three skills: %v", err)
	}
	if _, err := lib.Set(names); err == nil || !strings.Contains(err.Error(), "over the limit of 262144") {
		t.Errorf("five skills = %v", err)
	}
}

// The example skills in the repository's skills/ load, with the rules their
// text promises, and nothing else sits there that vidan would not load.
func TestExampleSkills(t *testing.T) {
	lib := mustLoad(t, filepath.Join("..", "..", "skills"))
	want := map[string][]string{
		"review-general": {"G1", "G2", "G3", "G4"},
		"blast-radius":   {"B1", "B2", "B3"},
	}
	for _, s := range lib.Skills() {
		if s.Err != nil {
			t.Errorf("%s: %v", s.Name, s.Err)
			continue
		}
		var ids []string
		for _, r := range s.Rules {
			ids = append(ids, r.ID)
		}
		if w, ok := want[s.Name]; !ok {
			t.Errorf("skills/%s is not an example this test knows", s.Name)
		} else if !slices.Equal(ids, w) {
			t.Errorf("%s rules = %v, want %v", s.Name, ids, w)
		}
		delete(want, s.Name)
	}
	if len(want) > 0 {
		t.Errorf("example skills missing: %v", want)
	}
}
