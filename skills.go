package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ParseSkillFrontmatter 将 SKILL.md 拆成简单元数据和正文。
func ParseSkillFrontmatter(content string) (map[string]string, string) {
	meta := make(map[string]string)
	if !strings.HasPrefix(content, "---") {
		return meta, content
	}

	endOffset := strings.Index(content[3:], "\n---")
	if endOffset < 0 {
		return meta, content
	}
	end := endOffset + 3
	for _, line := range strings.Split(strings.TrimSpace(content[3:end]), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		meta[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), "\"'")
	}
	body := strings.TrimLeft(content[end+4:], "\n")
	return meta, body
}

// LoadInstructions 加载用户级和项目级的长期说明，忽略不可读文件。
func LoadInstructions(cwd string) string {
	paths := []string{
		ExpandPath("~/.codex/AGENTS.md"),
		filepath.Join(cwd, "AGENTS.md"),
		filepath.Join(cwd, "CLAUDE.md"),
	}
	parts := make([]string, 0, len(paths))
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		content, err := SafeRead(path)
		if err != nil {
			continue
		}
		parts = append(parts, fmt.Sprintf("<!-- %s -->\n%s", filepath.Base(path), strings.TrimSpace(content)))
	}

	patterns := []string{
		filepath.Join(cwd, ".cursor/rules/*.mdc"),
		filepath.Join(cwd, ".claude/rules/*.md"),
	}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, path := range matches {
			content, err := SafeRead(path)
			if err != nil {
				continue
			}
			parts = append(parts, fmt.Sprintf("<!-- %s -->\n%s", path, strings.TrimSpace(content)))
		}
	}
	return strings.Join(parts, "\n\n")
}

// FormatSkillsCatalog 将 skills 整理成系统提示词中的简短目录。
func FormatSkillsCatalog(skills []NormalizedSkill) string {
	if len(skills) == 0 {
		return ""
	}
	lines := []string{
		"下面这些是可用的 skills。相关时请用 Read 工具读取对应的 skill 文件。",
		"",
		"<available_skills>",
	}
	for _, skill := range skills {
		lines = append(lines,
			"  <skill>",
			fmt.Sprintf("    <name>%s</name>", skill.Name),
			fmt.Sprintf("    <description>%s</description>", skill.Description),
			fmt.Sprintf("    <location>%s</location>", skill.Path),
			fmt.Sprintf("    <source>%s</source>", skill.Source),
			"  </skill>",
		)
	}
	lines = append(lines, "</available_skills>")
	return strings.Join(lines, "\n")
}

// LoadSkillBody 读取完整的 SKILL.md 内容。
func LoadSkillBody(path string) (string, error) {
	return SafeRead(path)
}

// FindSkillMatches 按 id、名称、描述或路径查找 skill，精确匹配优先。
func FindSkillMatches(skills []NormalizedSkill, query string) []NormalizedSkill {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return []NormalizedSkill{}
	}

	exact := make([]NormalizedSkill, 0)
	for _, skill := range skills {
		if strings.ToLower(skill.ID) == needle ||
			strings.ToLower(skill.Name) == needle ||
			strings.ToLower(skill.Path) == needle {
			exact = append(exact, skill)
		}
	}
	if len(exact) > 0 {
		return exact
	}

	partial := make([]NormalizedSkill, 0)
	for _, skill := range skills {
		if strings.Contains(strings.ToLower(skill.ID), needle) ||
			strings.Contains(strings.ToLower(skill.Name), needle) ||
			strings.Contains(strings.ToLower(skill.Description), needle) ||
			strings.Contains(strings.ToLower(skill.Path), needle) {
			partial = append(partial, skill)
		}
	}
	return partial
}

// BuildSystemPrompt 构建基础系统提示词并附加本地说明和 skills 上下文。
func BuildSystemPrompt(cwd string, skills []NormalizedSkill) string {
	parts := []string{
		fmt.Sprintf("Concise coding assistant. cwd: %s", cwd),
		"For multi-step work, keep a numbered plan in [PLAN]...[/PLAN] tags, execute one step at a time, and revise the plan when steps fail.",
	}
	if instructions := LoadInstructions(cwd); instructions != "" {
		parts = append(parts, "\n## Project instructions\n"+instructions)
	}
	if catalog := FormatSkillsCatalog(skills); catalog != "" {
		parts = append(parts,
			"\n## Skills\nUse the `list_skills` tool to inspect available skills, and `load_skill` to load a relevant one before acting.\n"+catalog,
		)
	}
	return strings.Join(parts, "\n")
}

// ListSkillsText 生成人类可读的 skills 列表。
func ListSkillsText(skills []NormalizedSkill) string {
	if len(skills) == 0 {
		return "No skills found."
	}
	lines := make([]string, 0, len(skills)*2)
	for _, skill := range skills {
		lines = append(lines,
			fmt.Sprintf("  %s | %s [%s] — %s", skill.ID, skill.Name, skill.Source, skill.Description),
			fmt.Sprintf("    %s", skill.Path),
		)
	}
	return strings.Join(lines, "\n")
}
