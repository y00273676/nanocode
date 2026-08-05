package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SessionCodec 定义会话文本的显式编解码能力。
type SessionCodec interface {
	Encode(payload string) (string, error)
	Decode(payload string) (string, error)
}

// PlaintextSessionCodec 保持 Python 默认的未加密落盘格式。
type PlaintextSessionCodec struct{}

func (PlaintextSessionCodec) Encode(payload string) (string, error) { return payload, nil }
func (PlaintextSessionCodec) Decode(payload string) (string, error) { return payload, nil }

// SessionState 是可恢复的消息、计划和元数据快照。
type SessionState struct {
	Messages  []map[string]any
	PlanState PlanState
	Metadata  map[string]any
}

// NewSessionState 返回字段容器均可直接使用的空会话。
func NewSessionState() SessionState {
	return SessionState{
		Messages:  []map[string]any{},
		PlanState: NewPlanState(),
		Metadata:  map[string]any{},
	}
}

// ToMap 转换为 Python checkpoint 兼容的 JSON 对象。
func (state SessionState) ToMap() map[string]any {
	messages := make([]any, 0, len(state.Messages))
	for _, message := range state.Messages {
		messages = append(messages, cloneSessionMap(message))
	}
	metadata := cloneSessionMap(state.Metadata)
	if metadata == nil {
		metadata = map[string]any{}
	}
	return map[string]any{
		"messages":   messages,
		"plan_state": state.PlanState.ToMap(),
		"metadata":   metadata,
	}
}

// SessionStateFromMap 严格恢复容器结构，并兼容旧 checkpoint 的缺失或 null 字段。
func SessionStateFromMap(data map[string]any) (SessionState, error) {
	if data == nil {
		return SessionState{}, errors.New("session state must be an object")
	}
	state := NewSessionState()

	if raw, exists := data["messages"]; exists && raw != nil {
		items, ok := raw.([]any)
		if !ok {
			return SessionState{}, errors.New("session messages must be a list")
		}
		state.Messages = make([]map[string]any, 0, len(items))
		for index, item := range items {
			message, ok := item.(map[string]any)
			if !ok {
				return SessionState{}, fmt.Errorf("session message at index %d must be an object", index)
			}
			state.Messages = append(state.Messages, cloneSessionMap(message))
		}
	}

	if raw, exists := data["plan_state"]; exists && raw != nil {
		plan, ok := raw.(map[string]any)
		if !ok {
			return SessionState{}, errors.New("session plan_state must be an object")
		}
		if rawSteps, exists := plan["steps"]; exists && rawSteps != nil {
			steps, ok := rawSteps.([]any)
			if !ok {
				return SessionState{}, errors.New("session plan_state.steps must be a list")
			}
			for index, item := range steps {
				if _, ok := item.(map[string]any); !ok {
					return SessionState{}, fmt.Errorf("session plan step at index %d must be an object", index)
				}
			}
		}
		state.PlanState = PlanStateFromMap(plan)
	}

	if raw, exists := data["metadata"]; exists && raw != nil {
		metadata, ok := raw.(map[string]any)
		if !ok {
			return SessionState{}, errors.New("session metadata must be an object")
		}
		state.Metadata = cloneSessionMap(metadata)
	}
	return state, nil
}

// SessionStoreConfig 描述会话文件、过期时间和显式 codec。
type SessionStoreConfig struct {
	Path   string
	MaxAge time.Duration
	Codec  SessionCodec
	Clock  func() time.Time
}

// SessionStore 以原子替换和内容 revision 保存 checkpoint。
type SessionStore struct {
	Path   string
	MaxAge time.Duration

	mu       sync.Mutex
	revision string
	codec    SessionCodec
	clock    func() time.Time
	write    func(string, string) error
}

// NewSessionStore 创建默认明文 session store。
func NewSessionStore(path string) (*SessionStore, error) {
	return NewSessionStoreWithConfig(SessionStoreConfig{Path: path})
}

// NewSessionStoreWithConfig 创建可注入 codec 和时钟的 session store。
func NewSessionStoreWithConfig(config SessionStoreConfig) (*SessionStore, error) {
	if strings.TrimSpace(config.Path) == "" {
		return nil, errors.New("session path must not be empty")
	}
	path, err := canonicalPath(config.Path)
	if err != nil {
		return nil, fmt.Errorf("resolving session path: %w", err)
	}
	codec := config.Codec
	if codec == nil {
		codec = PlaintextSessionCodec{}
	}
	clock := config.Clock
	if clock == nil {
		clock = time.Now
	}
	return &SessionStore{
		Path: path, MaxAge: config.MaxAge, codec: codec, clock: clock, write: SafeWrite,
	}, nil
}

// SessionStoreFromEnv 按工作区选择 checkpoint，并按需启用 Fernet 认证加密。
func SessionStoreFromEnv(cwd string) (*SessionStore, error) {
	var codec SessionCodec
	if key := os.Getenv("NANOCODE_SESSION_ENCRYPTION_KEY"); key != "" {
		fernet, err := NewFernetSessionCodec(key)
		if err != nil {
			return nil, err
		}
		codec = fernet
	}
	path := os.Getenv("NANOCODE_SESSION_FILE")
	if path == "" {
		workspace, err := canonicalPath(cwd)
		if err != nil {
			return nil, fmt.Errorf("resolving session workspace: %w", err)
		}
		digest := sha256.Sum256([]byte(workspace))
		path = filepath.Join("~/.nanocode/sessions", hex.EncodeToString(digest[:])[:16]+".json")
	}
	return NewSessionStoreWithConfig(SessionStoreConfig{
		Path: path, MaxAge: sessionMaxAgeFromEnv(os.Getenv("NANOCODE_SESSION_MAX_AGE_DAYS")),
		Codec: codec,
	})
}

// Load 恢复最近 checkpoint；缺失、损坏或不合法内容均返回 nil。
func (store *SessionStore) Load() (*SessionState, error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	info, err := os.Stat(store.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			store.revision = ""
		}
		return nil, nil
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	if store.MaxAge != 0 && store.clock().Sub(info.ModTime()) > store.MaxAge {
		if err := store.clearLocked(); err != nil {
			return nil, err
		}
		return nil, nil
	}

	raw, err := SafeRead(store.Path)
	if err != nil {
		return nil, nil
	}
	decoded, err := store.codec.Decode(raw)
	if err != nil {
		return nil, nil
	}
	data, err := decodeSessionObject(decoded)
	if err != nil {
		return nil, nil
	}
	state, err := SessionStateFromMap(data)
	if err != nil {
		return nil, nil
	}
	store.revision = sessionPayloadRevision(raw)
	return &state, nil
}

// Save 原子保存一份可恢复 checkpoint。
func (store *SessionStore) Save(messages []map[string]any, planState PlanState, metadata ...map[string]any) error {
	values := map[string]any{}
	if len(metadata) > 0 && metadata[0] != nil {
		values = metadata[0]
	}
	return store.Checkpoint(SessionState{Messages: messages, PlanState: planState, Metadata: values})
}

// Checkpoint 保存完整会话状态。
func (store *SessionStore) Checkpoint(state SessionState) error {
	store.mu.Lock()
	defer store.mu.Unlock()

	directory := filepath.Dir(store.Path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("creating session directory: %w", err)
	}
	_ = os.Chmod(directory, 0o700)

	unlock, err := lockSessionFile(store.Path + ".lock")
	if err != nil {
		return fmt.Errorf("locking session: %w", err)
	}
	saveErr := store.saveLocked(state)
	unlockErr := unlock()
	if saveErr != nil {
		return saveErr
	}
	if unlockErr != nil {
		return fmt.Errorf("unlocking session: %w", unlockErr)
	}
	return nil
}

func (store *SessionStore) saveLocked(state SessionState) error {
	if store.revision != "" {
		if _, err := os.Stat(store.Path); err == nil {
			current, err := SafeRead(store.Path)
			if err != nil {
				return fmt.Errorf("reading current session: %w", err)
			}
			if sessionPayloadRevision(current) != store.revision {
				return &SessionConflictError{Path: store.Path}
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("stating current session: %w", err)
		}
	}

	payload, err := encodeSessionState(state)
	if err != nil {
		return err
	}
	serialized, err := store.codec.Encode(payload)
	if err != nil {
		return fmt.Errorf("encoding session: %w", err)
	}
	temp, err := createAtomicTemp(filepath.Dir(store.Path), ".nanocode-session-")
	if err != nil {
		return fmt.Errorf("creating session checkpoint: %w", err)
	}
	tempPath := temp.Name()
	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		_ = os.Remove(tempPath)
		return fmt.Errorf("protecting session checkpoint: %w", err)
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("closing session checkpoint: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tempPath)
		}
	}()

	if err := store.write(tempPath, serialized); err != nil {
		return fmt.Errorf("writing session checkpoint: %w", err)
	}
	if err := os.Rename(tempPath, store.Path); err != nil {
		return fmt.Errorf("replacing session checkpoint: %w", err)
	}
	committed = true
	_ = os.Chmod(store.Path, 0o600)
	store.revision = sessionPayloadRevision(serialized)
	return nil
}

// Clear 删除 checkpoint；不存在时仍成功。
func (store *SessionStore) Clear() error {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.clearLocked()
}

func (store *SessionStore) clearLocked() error {
	if err := os.Remove(store.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("clearing session: %w", err)
	}
	store.revision = ""
	return nil
}

// SessionConflictError 表示另一个进程已更新同一 checkpoint。
type SessionConflictError struct{ Path string }

func (err *SessionConflictError) Error() string {
	return "session was modified by another nanocode process; restore before saving"
}

func decodeSessionObject(payload string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("session contains trailing JSON")
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("session state must be an object")
	}
	return object, nil
}

func encodeSessionState(state SessionState) (string, error) {
	messages := state.Messages
	if messages == nil {
		messages = []map[string]any{}
	}
	metadata := state.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	payload := struct {
		Messages  []map[string]any `json:"messages"`
		PlanState PlanState        `json:"plan_state"`
		Metadata  map[string]any   `json:"metadata"`
	}{Messages: messages, PlanState: normalizeSessionPlan(state.PlanState), Metadata: metadata}

	var output bytes.Buffer
	encoder := json.NewEncoder(&output)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(payload); err != nil {
		return "", fmt.Errorf("encoding session JSON: %w", err)
	}
	return strings.TrimSuffix(output.String(), "\n"), nil
}

func normalizeSessionPlan(state PlanState) PlanState {
	if state.Status != "active" && state.Status != "completed" && state.Status != "abandoned" {
		state.Status = "abandoned"
	}
	if state.Steps == nil {
		state.Steps = []PlanStep{}
	}
	return state
}

func sessionPayloadRevision(payload string) string {
	digest := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(digest[:])
}

func sessionMaxAgeFromEnv(value string) time.Duration {
	if value == "" {
		return 0
	}
	days, err := strconv.ParseFloat(value, 64)
	if err != nil || days <= 0 || math.IsNaN(days) {
		return 0
	}
	if math.IsInf(days, 1) || days > float64(math.MaxInt64)/float64(24*time.Hour) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(days * float64(24*time.Hour))
}

func cloneSessionMap(source map[string]any) map[string]any {
	if source == nil {
		return nil
	}
	clone := make(map[string]any, len(source))
	for key, value := range source {
		clone[key] = value
	}
	return clone
}
