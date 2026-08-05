package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// SnapshotRecorder 是文件工具与 agent 循环注入的快照能力。
type SnapshotRecorder interface {
	BeginBatch()
	CommitBatch()
	DiscardBatch()
	RollbackBatch() error
	RecordFile(path string) error
	RecordBash(command string)
	Undo() ToolResult
	Diff(path string) ToolResult
	Baseline(path string) (content *string, found bool)
	Clear()
}

type snapshotEntry struct{ files []snapshotFile }
type snapshotFile struct {
	path    string
	content *string
}

// SnapshotStore 是与一次对话同生命周期的线程安全内存快照栈。
type SnapshotStore struct {
	mu           sync.Mutex
	stack        []snapshotEntry
	pending      []snapshotFile
	pendingIndex map[string]int
	batchOpen    bool
	baselines    map[string]*string
}

// NewSnapshotStore 创建显式注入的快照存储。
func NewSnapshotStore() *SnapshotStore { return &SnapshotStore{baselines: make(map[string]*string)} }

// Clear 清空快照、未提交 batch 和 diff 基线。
func (s *SnapshotStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stack = nil
	s.pending = nil
	s.pendingIndex = nil
	s.batchOpen = false
	s.baselines = make(map[string]*string)
}

// BeginBatch 开始收集一批变更的前镜像。
func (s *SnapshotStore) BeginBatch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = nil
	s.pendingIndex = make(map[string]int)
	s.batchOpen = true
}

// DiscardBatch 丢弃当前 batch，不恢复文件。
func (s *SnapshotStore) DiscardBatch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = nil
	s.pendingIndex = nil
	s.batchOpen = false
}

// CommitBatch 把非空 batch 推入 undo 栈。
func (s *SnapshotStore) CommitBatch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) > 0 {
		entry := snapshotEntry{files: cloneSnapshotFiles(s.pending)}
		s.stack = append(s.stack, entry)
		if s.baselines == nil {
			s.baselines = make(map[string]*string)
		}
		for _, file := range entry.files {
			s.baselines[file.path] = cloneString(file.content)
		}
	}
	s.pending, s.pendingIndex, s.batchOpen = nil, nil, false
}

// RollbackBatch 恢复当前 batch；失败时保留快照供重试。
func (s *SnapshotStore) RollbackBatch() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := restoreSnapshotFiles(s.pending); err != nil {
		return err
	}
	s.pending, s.pendingIndex, s.batchOpen = nil, nil, false
	return nil
}

// RecordFile 只记录 batch 中某路径的第一次前镜像。
func (s *SnapshotStore) RecordFile(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolving snapshot path %s: %w", path, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.batchOpen {
		s.pendingIndex = make(map[string]int)
		s.batchOpen = true
	}
	if _, exists := s.pendingIndex[absolute]; exists {
		return nil
	}
	content, err := readSnapshotFile(absolute)
	if err != nil {
		return err
	}
	s.pendingIndex[absolute] = len(s.pending)
	s.pending = append(s.pending, snapshotFile{path: absolute, content: content})
	return nil
}

// RecordBash 不推断 shell 的副作用，避免创建误导快照。
func (s *SnapshotStore) RecordBash(command string) { _ = command }

// Undo 恢复最近一次提交；失败时保留栈顶供重试。
func (s *SnapshotStore) Undo() ToolResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.stack) == 0 {
		return FatalResult(ErrorType("nothing_to_undo"), "nothing to undo", "", nil, nil)
	}
	entry := s.stack[len(s.stack)-1]
	if err := restoreSnapshotFiles(entry.files); err != nil {
		return ToolResult{Content: "failed to restore undo snapshot: " + err.Error(), ErrorType: ErrorType("undo_failed"), Retryable: true, Suggestion: "Fix the restore error and retry undo"}
	}
	s.stack = s.stack[:len(s.stack)-1]
	if s.baselines == nil {
		s.baselines = make(map[string]*string)
	}
	parts := make([]string, 0, len(entry.files))
	for _, file := range entry.files {
		s.baselines[file.path] = cloneString(file.content)
		if file.content == nil {
			parts = append(parts, "removed "+file.path)
		} else {
			parts = append(parts, file.path)
		}
	}
	if len(parts) == 0 {
		return SuccessResult("ok", nil, nil)
	}
	return SuccessResult("ok: restored "+strings.Join(parts, ", "), nil, nil)
}

// Diff 生成文件相对最近前镜像的 unified diff。
func (s *SnapshotStore) Diff(path string) ToolResult {
	baseline, found := s.Baseline(path)
	if !found {
		return FatalResult(ErrorType("no_baseline"), "no baseline for this file (no prior write/edit recorded)", "", nil, nil)
	}
	current, err := SafeRead(path)
	if err != nil {
		return FormatToolError(err)
	}
	before := ""
	if baseline != nil {
		before = *baseline
	}
	return SuccessResult(UnifiedDiff(before, current, path), nil, nil)
}

// Baseline 返回前镜像；found 区分无基线与新建文件的 nil 基线。
func (s *SnapshotStore) Baseline(path string) (*string, bool) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	content, found := s.baselines[absolute]
	return cloneString(content), found
}

func readSnapshotFile(path string) (*string, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stating snapshot file %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	content, err := SafeRead(path)
	if err != nil {
		return nil, fmt.Errorf("reading snapshot file %s: %w", path, err)
	}
	return &content, nil
}

func restoreSnapshotFiles(files []snapshotFile) error {
	for _, file := range files {
		if file.content != nil {
			if err := SafeWrite(file.path, *file.content); err != nil {
				return fmt.Errorf("restoring %s: %w", file.path, err)
			}
			continue
		}
		info, err := os.Stat(file.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("stating %s for restore: %w", file.path, err)
		}
		if info.Mode().IsRegular() {
			if err := os.Remove(file.path); err != nil {
				return fmt.Errorf("removing %s: %w", file.path, err)
			}
			continue
		}
		return fmt.Errorf("restoring %s: expected path to be absent, found %s", file.path, info.Mode().Type())
	}
	return nil
}

func cloneSnapshotFiles(files []snapshotFile) []snapshotFile {
	result := make([]snapshotFile, len(files))
	for i, file := range files {
		result[i] = snapshotFile{path: file.path, content: cloneString(file.content)}
	}
	return result
}
func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
