package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var hunkHeaderPattern = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// ApplyUnifiedPatch 将 unified diff hunks 应用到文本。
func ApplyUnifiedPatch(content, patch string) (string, error) {
	patch = strings.Trim(patch, "\n")
	if strings.TrimSpace(patch) == "" {
		return "", NewToolError("empty patch", ErrorTypeTool, "")
	}

	trailingNewline := content == "" || strings.HasSuffix(content, "\n")
	lines := splitTextLines(content)
	diffLines := strings.Split(patch, "\n")
	out := make([]string, 0, len(lines))
	srcIndex := 0

	for i := 0; i < len(diffLines); {
		line := strings.TrimSuffix(diffLines[i], "\r")
		if !strings.HasPrefix(line, "@@") {
			i++
			continue
		}
		match := hunkHeaderPattern.FindStringSubmatch(line)
		if match == nil {
			return "", NewToolError("invalid hunk header: "+line, ErrorTypeTool, "")
		}
		oldStart, _ := strconv.Atoi(match[1])
		hunkStart := 0
		if oldStart > 0 {
			hunkStart = oldStart - 1
		}
		if hunkStart < srcIndex || hunkStart > len(lines) {
			return "", NewToolError(fmt.Sprintf("context mismatch at line %d", hunkStart+1), ErrorTypeTool, "")
		}
		out = append(out, lines[srcIndex:hunkStart]...)
		srcIndex = hunkStart
		i++

		for i < len(diffLines) && !strings.HasPrefix(diffLines[i], "@@") {
			hunkLine := strings.TrimSuffix(diffLines[i], "\r")
			if strings.HasPrefix(hunkLine, "\\") || hunkLine == "" {
				i++
				continue
			}
			tag, text := hunkLine[0], hunkLine[1:]
			switch tag {
			case ' ':
				if srcIndex >= len(lines) || lines[srcIndex] != text {
					return "", NewToolError(fmt.Sprintf("context mismatch at line %d", srcIndex+1), ErrorTypeTool, "")
				}
				out = append(out, lines[srcIndex])
				srcIndex++
			case '-':
				if srcIndex >= len(lines) || lines[srcIndex] != text {
					return "", NewToolError(fmt.Sprintf("delete mismatch at line %d", srcIndex+1), ErrorTypeTool, "")
				}
				srcIndex++
			case '+':
				out = append(out, text)
			default:
				return "", NewToolError("invalid hunk line: "+hunkLine, ErrorTypeTool, "")
			}
			i++
		}
	}
	out = append(out, lines[srcIndex:]...)
	return joinTextLines(out, trailingNewline), nil
}

// UnifiedDiff 生成单文件 unified diff。
func UnifiedDiff(before, after, path string) string {
	a, b := splitTextLines(before), splitTextLines(after)
	groups := groupedOpcodes(sequenceOpcodes(a, b), 3)
	if len(groups) == 0 {
		return "(no changes)"
	}

	lines := []string{"--- a/" + path, "+++ b/" + path}
	for _, group := range groups {
		first, last := group[0], group[len(group)-1]
		lines = append(lines, fmt.Sprintf("@@ -%s +%s @@", formatUnifiedRange(first.i1, last.i2), formatUnifiedRange(first.j1, last.j2)))
		for _, code := range group {
			if code.tag == "equal" {
				for _, line := range a[code.i1:code.i2] {
					lines = append(lines, " "+line)
				}
				continue
			}
			if code.tag == "replace" || code.tag == "delete" {
				for _, line := range a[code.i1:code.i2] {
					lines = append(lines, "-"+line)
				}
			}
			if code.tag == "replace" || code.tag == "insert" {
				for _, line := range b[code.j1:code.j2] {
					lines = append(lines, "+"+line)
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

type matchBlock struct{ i, j, size int }
type diffOpcode struct {
	tag            string
	i1, i2, j1, j2 int
}

func sequenceOpcodes(a, b []string) []diffOpcode {
	b2j := make(map[string][]int)
	for j, line := range b {
		b2j[line] = append(b2j[line], j)
	}
	if len(b) >= 200 {
		limit := len(b)/100 + 1
		for line, indexes := range b2j {
			if len(indexes) > limit {
				delete(b2j, line)
			}
		}
	}

	findLongest := func(alo, ahi, blo, bhi int) matchBlock {
		best := matchBlock{i: alo, j: blo}
		previous := map[int]int{}
		for i := alo; i < ahi; i++ {
			current := map[int]int{}
			for _, j := range b2j[a[i]] {
				if j < blo {
					continue
				}
				if j >= bhi {
					break
				}
				size := previous[j-1] + 1
				current[j] = size
				if size > best.size {
					best = matchBlock{i: i - size + 1, j: j - size + 1, size: size}
				}
			}
			previous = current
		}
		for best.i > alo && best.j > blo && a[best.i-1] == b[best.j-1] {
			best.i--
			best.j--
			best.size++
		}
		for best.i+best.size < ahi && best.j+best.size < bhi && a[best.i+best.size] == b[best.j+best.size] {
			best.size++
		}
		return best
	}

	queue := [][4]int{{0, len(a), 0, len(b)}}
	blocks := []matchBlock{}
	for len(queue) > 0 {
		last := len(queue) - 1
		rangeBlock := queue[last]
		queue = queue[:last]
		block := findLongest(rangeBlock[0], rangeBlock[1], rangeBlock[2], rangeBlock[3])
		if block.size == 0 {
			continue
		}
		blocks = append(blocks, block)
		if rangeBlock[0] < block.i && rangeBlock[2] < block.j {
			queue = append(queue, [4]int{rangeBlock[0], block.i, rangeBlock[2], block.j})
		}
		if block.i+block.size < rangeBlock[1] && block.j+block.size < rangeBlock[3] {
			queue = append(queue, [4]int{block.i + block.size, rangeBlock[1], block.j + block.size, rangeBlock[3]})
		}
	}
	sort.Slice(blocks, func(i, j int) bool {
		if blocks[i].i != blocks[j].i {
			return blocks[i].i < blocks[j].i
		}
		return blocks[i].j < blocks[j].j
	})
	blocks = append(blocks, matchBlock{i: len(a), j: len(b)})

	opcodes := []diffOpcode{}
	i, j := 0, 0
	for _, block := range blocks {
		tag := ""
		switch {
		case i < block.i && j < block.j:
			tag = "replace"
		case i < block.i:
			tag = "delete"
		case j < block.j:
			tag = "insert"
		}
		if tag != "" {
			opcodes = append(opcodes, diffOpcode{tag: tag, i1: i, i2: block.i, j1: j, j2: block.j})
		}
		i, j = block.i+block.size, block.j+block.size
		if block.size > 0 {
			opcodes = append(opcodes, diffOpcode{tag: "equal", i1: block.i, i2: i, j1: block.j, j2: j})
		}
	}
	return opcodes
}

func groupedOpcodes(codes []diffOpcode, context int) [][]diffOpcode {
	if len(codes) == 0 {
		codes = []diffOpcode{{tag: "equal", i2: 1, j2: 1}}
	} else {
		codes = append([]diffOpcode(nil), codes...)
	}
	if codes[0].tag == "equal" {
		codes[0].i1 = max(codes[0].i1, codes[0].i2-context)
		codes[0].j1 = max(codes[0].j1, codes[0].j2-context)
	}
	last := len(codes) - 1
	if codes[last].tag == "equal" {
		codes[last].i2 = min(codes[last].i2, codes[last].i1+context)
		codes[last].j2 = min(codes[last].j2, codes[last].j1+context)
	}

	groups, group := [][]diffOpcode{}, []diffOpcode{}
	for _, code := range codes {
		if code.tag == "equal" && code.i2-code.i1 > context*2 {
			leading := code
			leading.i2 = min(code.i2, code.i1+context)
			leading.j2 = min(code.j2, code.j1+context)
			group = append(group, leading)
			groups = append(groups, group)
			group = nil
			code.i1 = max(code.i1, code.i2-context)
			code.j1 = max(code.j1, code.j2-context)
		}
		group = append(group, code)
	}
	if len(group) > 0 && !(len(group) == 1 && group[0].tag == "equal") {
		groups = append(groups, group)
	}
	return groups
}

func formatUnifiedRange(start, stop int) string {
	beginning, length := start+1, stop-start
	if length == 1 {
		return strconv.Itoa(beginning)
	}
	if length == 0 {
		beginning--
	}
	return fmt.Sprintf("%d,%d", beginning, length)
}

func splitTextLines(text string) []string {
	if text == "" {
		return []string{}
	}
	if strings.HasSuffix(text, "\n") {
		text = strings.TrimSuffix(text, "\n")
	}
	return strings.Split(text, "\n")
}

func joinTextLines(lines []string, trailingNewline bool) string {
	if len(lines) == 0 {
		if trailingNewline {
			return "\n"
		}
		return ""
	}
	result := strings.Join(lines, "\n")
	if trailingNewline {
		result += "\n"
	}
	return result
}
