package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseSkillFrontmatter(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		wantMeta map[string]string
		wantBody string
	}{
		{
			name:     "no frontmatter",
			content:  "# Skill\nBody\n",
			wantMeta: map[string]string{},
			wantBody: "# Skill\nBody\n",
		},
		{
			name:    "metadata and body",
			content: "---\nname: 'review'\ndescription: \"Review: Go code\"\nignored\n---\n\n# Instructions\n",
			wantMeta: map[string]string{
				"name":        "review",
				"description": "Review: Go code",
			},
			wantBody: "# Instructions\n",
		},
		{
			name:     "unterminated frontmatter",
			content:  "---\nname: review\nbody",
			wantMeta: map[string]string{},
			wantBody: "---\nname: review\nbody",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			meta, body := ParseSkillFrontmatter(test.content)
			if !reflect.DeepEqual(meta, test.wantMeta) {
				t.Fatalf("ParseSkillFrontmatter() meta = %#v, want %#v", meta, test.wantMeta)
			}
			if body != test.wantBody {
				t.Fatalf("ParseSkillFrontmatter() body = %q, want %q", body, test.wantBody)
			}
		})
	}
}

func TestLoadInstructions(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("HOME", home)

	writeSkillTestFile(t, filepath.Join(home, ".codex", "AGENTS.md"), " user instructions \n")
	writeSkillTestFile(t, filepath.Join(cwd, "AGENTS.md"), "project instructions\n")
	writeSkillTestFile(t, filepath.Join(cwd, "CLAUDE.md"), "claude instructions\n")
	writeSkillTestFile(t, filepath.Join(cwd, ".cursor", "rules", "b.mdc"), "cursor b\n")
	writeSkillTestFile(t, filepath.Join(cwd, ".cursor", "rules", "a.mdc"), "cursor a\n")
	writeSkillTestFile(t, filepath.Join(cwd, ".claude", "rules", "a.md"), "claude rule\n")

	want := strings.Join([]string{
		"<!-- AGENTS.md -->\nuser instructions",
		"<!-- AGENTS.md -->\nproject instructions",
		"<!-- CLAUDE.md -->\nclaude instructions",
		"<!-- " + filepath.Join(cwd, ".cursor", "rules", "a.mdc") + " -->\ncursor a",
		"<!-- " + filepath.Join(cwd, ".cursor", "rules", "b.mdc") + " -->\ncursor b",
		"<!-- " + filepath.Join(cwd, ".claude", "rules", "a.md") + " -->\nclaude rule",
	}, "\n\n")
	if got := LoadInstructions(cwd); got != want {
		t.Fatalf("LoadInstructions() = %q, want %q", got, want)
	}
}

func TestLoadInstructionsSkipsUnreadableEntries(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(cwd, "AGENTS.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := LoadInstructions(cwd); got != "" {
		t.Fatalf("LoadInstructions() = %q, want empty", got)
	}
}

func TestFindSkillMatches(t *testing.T) {
	skills := []NormalizedSkill{
		{ID: "go-review", Name: "Go Review", Description: "Review Go code", Path: "/skills/go/SKILL.md", Source: "codex"},
		{ID: "python-review", Name: "Python Review", Description: "Review Python code", Path: "/skills/python/SKILL.md", Source: "claude"},
	}
	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "empty", query: "  ", want: []string{}},
		{name: "id exact is case insensitive", query: " GO-REVIEW ", want: []string{"go-review"}},
		{name: "name exact", query: "python review", want: []string{"python-review"}},
		{name: "path exact", query: "/SKILLS/GO/SKILL.MD", want: []string{"go-review"}},
		{name: "partial keeps order", query: "review", want: []string{"go-review", "python-review"}},
		{name: "description partial", query: "python code", want: []string{"python-review"}},
		{name: "not found", query: "rust", want: []string{}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			matches := FindSkillMatches(skills, test.query)
			got := make([]string, 0, len(matches))
			for _, match := range matches {
				got = append(got, match.ID)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("FindSkillMatches() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestSkillFormatting(t *testing.T) {
	skills := []NormalizedSkill{{
		ID: "review", Name: "Review", Description: "Review code", Path: "/tmp/review/SKILL.md", Source: "codex",
	}}
	wantCatalog := "下面这些是可用的 skills。相关时请用 Read 工具读取对应的 skill 文件。\n\n" +
		"<available_skills>\n" +
		"  <skill>\n" +
		"    <name>Review</name>\n" +
		"    <description>Review code</description>\n" +
		"    <location>/tmp/review/SKILL.md</location>\n" +
		"    <source>codex</source>\n" +
		"  </skill>\n" +
		"</available_skills>"
	if got := FormatSkillsCatalog(skills); got != wantCatalog {
		t.Fatalf("FormatSkillsCatalog() = %q, want %q", got, wantCatalog)
	}
	wantList := "  review | Review [codex] — Review code\n    /tmp/review/SKILL.md"
	if got := ListSkillsText(skills); got != wantList {
		t.Fatalf("ListSkillsText() = %q, want %q", got, wantList)
	}
	if got := FormatSkillsCatalog(nil); got != "" {
		t.Fatalf("FormatSkillsCatalog(nil) = %q, want empty", got)
	}
	if got := ListSkillsText(nil); got != "No skills found." {
		t.Fatalf("ListSkillsText(nil) = %q, want no-skills message", got)
	}
}

func TestLoadSkillBodyUsesSafeReadErrors(t *testing.T) {
	dir := t.TempDir()
	skillPath := filepath.Join(dir, "SKILL.md")
	writeSkillTestFile(t, skillPath, "---\r\nname: review\r\n---\r\nBody\r\n")
	body, err := LoadSkillBody(skillPath)
	if err != nil {
		t.Fatalf("LoadSkillBody() error = %v", err)
	}
	if body != "---\nname: review\n---\nBody\n" {
		t.Fatalf("LoadSkillBody() = %q, want normalized file contents", body)
	}

	path := filepath.Join(t.TempDir(), "missing", "SKILL.md")
	_, err = LoadSkillBody(path)
	if err == nil {
		t.Fatal("LoadSkillBody() error = nil, want structured error")
	}
	var toolErr *ToolError
	if !errors.As(err, &toolErr) {
		t.Fatalf("LoadSkillBody() error = %T, want *ToolError", err)
	}
	if toolErr.Type != ErrorType("not_found") {
		t.Fatalf("LoadSkillBody() error type = %q, want not_found", toolErr.Type)
	}
}

func TestBuildSystemPrompt(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("HOME", home)
	writeSkillTestFile(t, filepath.Join(cwd, "AGENTS.md"), "Always test.")
	skills := []NormalizedSkill{{
		ID: "review", Name: "Review", Description: "Review code", Path: "/tmp/review/SKILL.md", Source: "codex",
	}}

	got := BuildSystemPrompt(cwd, skills)
	want := "Concise coding assistant. cwd: " + cwd + "\n" +
		"For multi-step work, keep a numbered plan in [PLAN]...[/PLAN] tags, execute one step at a time, and revise the plan when steps fail.\n\n" +
		"## Project instructions\n<!-- AGENTS.md -->\nAlways test.\n\n" +
		"## Skills\nUse the `list_skills` tool to inspect available skills, and `load_skill` to load a relevant one before acting.\n" +
		"下面这些是可用的 skills。相关时请用 Read 工具读取对应的 skill 文件。\n\n" +
		"<available_skills>\n" +
		"  <skill>\n" +
		"    <name>Review</name>\n" +
		"    <description>Review code</description>\n" +
		"    <location>/tmp/review/SKILL.md</location>\n" +
		"    <source>codex</source>\n" +
		"  </skill>\n" +
		"</available_skills>"
	if got != want {
		t.Fatalf("BuildSystemPrompt() = %q, want %q", got, want)
	}
}

func writeSkillTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
