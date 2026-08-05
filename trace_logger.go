package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"
)

var (
	secretKeyPattern   = regexp.MustCompile(`(?i)(api[_-]?key|token|secret|password|authorization|cookie|credential|private[_-]?key|client[_-]?secret|session(?:[_-]?id)?|bearer)`)
	secretValuePattern = regexp.MustCompile(`(?is)(\bsk-[A-Za-z0-9_-]{8,}|\bBearer\s+[A-Za-z0-9._~+/=-]+|\bgh[pousr]_[A-Za-z0-9_]{20,}|\bxox[baprs]-[A-Za-z0-9-]{10,}|\bAKIA[0-9A-Z]{16}\b|-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----)`)
	querySecretPattern = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|access[_-]?token|token|secret|password|authorization|signature)=)[^&#\s]+`)
	envSecretPattern   = regexp.MustCompile(`(?i)\b([A-Za-z_][A-Za-z0-9_]*(?:TOKEN|SECRET|PASSWORD|API[_-]?KEY|PRIVATE[_-]?KEY))=([^\s]+)`)
)

// NewCorrelationID 创建不可从业务数据反推的关联 ID。
func NewCorrelationID(prefix string) string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		hash := sha256.Sum256([]byte(fmt.Sprintf("%d-%s", time.Now().UnixNano(), prefix)))
		copy(value[:], hash[:16])
	}
	return prefix + "_" + hex.EncodeToString(value[:])
}

// PayloadSummary 返回不含原文的稳定载荷摘要。
func PayloadSummary(value any) Metadata {
	redacted := redactTraceValue(value, "")
	encoded, err := marshalTraceJSON(redacted)
	if err != nil {
		encoded = []byte(fmt.Sprintf("<%T>", value))
	}
	hash := sha256.Sum256(encoded)
	summary := Metadata{"sha256": hex.EncodeToString(hash[:]), "bytes": len(encoded), "type": pythonTypeName(value)}
	switch item := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(item))
		for key := range item {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		if len(keys) > 32 {
			keys = keys[:32]
		}
		summary["keys"], summary["key_count"] = keys, len(item)
	case Metadata:
		keys := make([]string, 0, len(item))
		for key := range item {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		if len(keys) > 32 {
			keys = keys[:32]
		}
		summary["keys"], summary["key_count"] = keys, len(item)
	case []any:
		summary["item_count"] = len(item)
	case []string:
		summary["item_count"] = len(item)
	}
	return summary
}

func pythonTypeName(value any) string {
	switch value.(type) {
	case map[string]any, Metadata:
		return "dict"
	case []any, []string:
		return "list"
	case string:
		return "str"
	case []byte:
		return "bytes"
	case nil:
		return "NoneType"
	default:
		return fmt.Sprintf("%T", value)
	}
}

// TraceLogger 是可选的线程安全 JSONL 审计日志。
type TraceLogger struct {
	Path      string
	SessionID string
	MaxBytes  int64
	Retention int

	mu             sync.Mutex
	toolStarts     map[toolTimingKey]time.Time
	taskStarts     map[string]time.Time
	turnStarts     map[string]time.Time
	rollbackStarts map[string]time.Time
}

// NewTraceLogger 创建日志器；空 path 表示关闭。
func NewTraceLogger(path, sessionID string, maxBytes int64, retention int) *TraceLogger {
	if path != "" {
		path = ExpandPath(path)
		if resolved, err := filepath.Abs(path); err == nil {
			path = resolved
		}
	}
	if sessionID == "" {
		sessionID = NewCorrelationID("session")
	}
	if maxBytes < 0 {
		maxBytes = 0
	}
	if retention < 0 {
		retention = 0
	}
	return &TraceLogger{Path: path, SessionID: sessionID, MaxBytes: maxBytes, Retention: retention,
		toolStarts: make(map[toolTimingKey]time.Time), taskStarts: make(map[string]time.Time),
		turnStarts: make(map[string]time.Time), rollbackStarts: make(map[string]time.Time)}
}

// TraceLoggerFromEnv 按环境创建日志器。
func TraceLoggerFromEnv(cwd, sessionID string) *TraceLogger {
	path := os.Getenv("NANOCODE_TRACE_FILE")
	if path == "" && os.Getenv("NANOCODE_TRACE") == "1" {
		hash := sha256.Sum256([]byte(canonicalTracePath(cwd)))
		path = filepath.Join("~/.nanocode/traces", hex.EncodeToString(hash[:8])+".jsonl")
	}
	return NewTraceLogger(path, sessionID, int64(traceEnvInt("NANOCODE_TRACE_MAX_BYTES", 5*1024*1024)), traceEnvInt("NANOCODE_TRACE_RETENTION", 5))
}

func canonicalTracePath(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
			return resolved
		}
		return absolute
	}
	return path
}

// Enabled 报告 trace 是否开启。
func (t *TraceLogger) Enabled() bool { return t != nil && t.Path != "" }

// toolTimingKey 用完整调用作用域标识工具 timing，避免不同 agent 使用相同 tool ID 时串线。
type toolTimingKey struct {
	taskID    string
	turnID    string
	batchID   string
	toolUseID string
}

// makeToolTimingKey 为工具开始和结束事件生成相同的无歧义 key。
func makeToolTimingKey(taskID, turnID, batchID, toolUseID string) toolTimingKey {
	return toolTimingKey{taskID: taskID, turnID: turnID, batchID: batchID, toolUseID: toolUseID}
}

func (t *TraceLogger) TaskStart(input any) string {
	id := NewCorrelationID("task")
	t.mu.Lock()
	t.taskStarts[id] = time.Now()
	t.mu.Unlock()
	fields := Metadata{"task_id": id}
	if input != nil {
		fields["input_summary"] = PayloadSummary(input)
	}
	t.Record("task_start", fields)
	return id
}

func (t *TraceLogger) TaskEnd(taskID string, completed bool) {
	t.Record("task_end", Metadata{"task_id": taskID, "completed": completed, "duration_ms": t.popDuration(t.taskStarts, taskID)})
}

func (t *TraceLogger) TurnStart(taskID string) string {
	id := NewCorrelationID("turn")
	t.mu.Lock()
	t.turnStarts[id] = time.Now()
	t.mu.Unlock()
	t.Record("turn_start", Metadata{"task_id": taskID, "turn_id": id})
	return id
}

func (t *TraceLogger) TurnEnd(taskID, turnID string, completed bool) {
	t.Record("turn_end", Metadata{"task_id": taskID, "turn_id": turnID, "completed": completed, "duration_ms": t.popDuration(t.turnStarts, turnID)})
}

func (t *TraceLogger) ToolStart(taskID, turnID, batchID, tool, toolUseID string, input any) {
	timingKey := makeToolTimingKey(taskID, turnID, batchID, toolUseID)
	t.mu.Lock()
	t.toolStarts[timingKey] = time.Now()
	t.mu.Unlock()
	t.Record("tool_start", Metadata{"task_id": emptyToNil(taskID), "turn_id": emptyToNil(turnID), "batch_id": emptyToNil(batchID), "tool": tool, "tool_use_id": toolUseID, "input_summary": PayloadSummary(input)})
}

func (t *TraceLogger) ToolEnd(taskID, turnID, batchID, tool, toolUseID string, result ToolResult) {
	t.Record("tool_end", Metadata{"task_id": emptyToNil(taskID), "turn_id": emptyToNil(turnID), "batch_id": emptyToNil(batchID), "tool": tool, "tool_use_id": toolUseID,
		"duration_ms": t.popToolDuration(makeToolTimingKey(taskID, turnID, batchID, toolUseID)), "ok": result.OK, "error_type": emptyToNil(string(result.ErrorType)), "retryable": result.Retryable,
		"output_summary": PayloadSummary(result.Content), "metadata_summary": PayloadSummary(result.Metadata)})
}

func (t *TraceLogger) Retry(tool string, attempt int, delay time.Duration, err error, context Metadata) {
	fields := cloneMetadata(context)
	if fields == nil {
		fields = Metadata{}
	}
	fields["tool"], fields["attempt"], fields["delay_ms"], fields["error_summary"] = tool, attempt, delay.Milliseconds(), PayloadSummary(fmt.Sprint(err))
	t.Record("retry", fields)
}

func (t *TraceLogger) Rollback(phase, taskID, turnID, batchID string, causes []string, failure error) {
	fields := Metadata{"task_id": emptyToNil(taskID), "turn_id": emptyToNil(turnID), "batch_id": batchID, "caused_by_tool_ids": slices.Clone(causes)}
	if failure != nil {
		fields["error_summary"] = PayloadSummary(failure.Error())
	}
	t.mu.Lock()
	if phase == "start" {
		t.rollbackStarts[batchID] = time.Now()
	} else if phase == "completed" || phase == "failed" || phase == "discarded" {
		fields["duration_ms"] = durationMilliseconds(t.rollbackStarts[batchID])
		delete(t.rollbackStarts, batchID)
	}
	t.mu.Unlock()
	t.Record("rollback_"+phase, fields)
}

// RecordApprovalEvent 适配 ApprovalPolicy 审计回调。
func (t *TraceLogger) RecordApprovalEvent(event ApprovalAuditEvent) {
	fields := Metadata{"approval_id": event.ApprovalID}
	for key, value := range event.Context {
		fields[key] = value
	}
	if event.Phase == "requested" {
		fields["tool"] = event.Request.ToolName
		fields["input_summary"] = PayloadSummary(event.Request.Args)
		t.Record("approval_requested", fields)
		return
	}
	if event.Decision != nil {
		fields["approved"] = event.Decision.Allowed()
		fields["reason_summary"] = PayloadSummary(event.Decision.Reason)
	}
	t.Record("approval_decision", fields)
}

// Record 写入一条已脱敏事件；日志错误不改变 agent 行为。
func (t *TraceLogger) Record(event string, fields Metadata) {
	if !t.Enabled() {
		return
	}
	payload := Metadata{"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "event": event, "session_id": t.SessionID}
	for key, value := range fields {
		payload[key] = redactTraceValue(value, key)
	}
	encoded, err := marshalTraceJSON(payload)
	if err != nil {
		return
	}
	encoded = append(encoded, '\n')
	t.mu.Lock()
	defer t.mu.Unlock()
	directory := filepath.Dir(t.Path)
	if os.MkdirAll(directory, 0o700) != nil {
		return
	}
	_ = os.Chmod(directory, 0o700)
	if t.rotateIfNeeded(int64(len(encoded))) != nil {
		return
	}
	if SafeAppend(t.Path, string(encoded)) == nil {
		_ = os.Chmod(t.Path, 0o600)
	}
}

func marshalTraceJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte{'\n'}), nil
}

func (t *TraceLogger) rotateIfNeeded(incoming int64) error {
	if t.MaxBytes <= 0 {
		return nil
	}
	info, err := os.Stat(t.Path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || info.Size()+incoming <= t.MaxBytes {
		return err
	}
	if t.Retention <= 0 {
		return os.Remove(t.Path)
	}
	_ = os.Remove(fmt.Sprintf("%s.%d", t.Path, t.Retention))
	for index := t.Retention - 1; index > 0; index-- {
		source := fmt.Sprintf("%s.%d", t.Path, index)
		if _, err := os.Stat(source); err == nil {
			if err := os.Rename(source, fmt.Sprintf("%s.%d", t.Path, index+1)); err != nil {
				return err
			}
		}
	}
	return os.Rename(t.Path, t.Path+".1")
}

func (t *TraceLogger) popDuration(values map[string]time.Time, id string) any {
	t.mu.Lock()
	started, ok := values[id]
	delete(values, id)
	t.mu.Unlock()
	if !ok {
		return nil
	}
	return durationMilliseconds(started)
}

func (t *TraceLogger) popToolDuration(key toolTimingKey) any {
	t.mu.Lock()
	started, ok := t.toolStarts[key]
	delete(t.toolStarts, key)
	t.mu.Unlock()
	if !ok {
		return nil
	}
	return durationMilliseconds(started)
}

func durationMilliseconds(started time.Time) int64 {
	if started.IsZero() {
		return 0
	}
	return max(0, time.Since(started).Milliseconds())
}

func emptyToNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func redactTraceValue(value any, key string) any {
	if secretKeyPattern.MatchString(key) {
		return "[REDACTED]"
	}
	switch item := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(item))
		for childKey, child := range item {
			result[childKey] = redactTraceValue(child, childKey)
		}
		return result
	case Metadata:
		result := make(Metadata, len(item))
		for childKey, child := range item {
			result[childKey] = redactTraceValue(child, childKey)
		}
		return result
	case []any:
		result := make([]any, len(item))
		for index, child := range item {
			result[index] = redactTraceValue(child, key)
		}
		return result
	case []string:
		result := make([]any, len(item))
		for index, child := range item {
			result[index] = redactTraceValue(child, key)
		}
		return result
	case []byte:
		hash := sha256.Sum256(item)
		return Metadata{"sha256": hex.EncodeToString(hash[:]), "bytes": len(item)}
	case string:
		text := secretValuePattern.ReplaceAllString(item, "[REDACTED]")
		text = querySecretPattern.ReplaceAllString(text, "${1}[REDACTED]")
		return envSecretPattern.ReplaceAllString(text, "${1}=[REDACTED]")
	default:
		return redactReflectedTraceValue(value, key)
	}
}

func redactReflectedTraceValue(value any, key string) any {
	reflected := reflect.ValueOf(value)
	if !reflected.IsValid() {
		return nil
	}
	switch reflected.Kind() {
	case reflect.Map:
		result := make(map[string]any, reflected.Len())
		iterator := reflected.MapRange()
		for iterator.Next() {
			childKey := fmt.Sprint(iterator.Key().Interface())
			child := iterator.Value()
			if child.IsValid() && child.CanInterface() {
				result[childKey] = redactTraceValue(child.Interface(), childKey)
			}
		}
		return result
	case reflect.Slice, reflect.Array:
		result := make([]any, reflected.Len())
		for index := 0; index < reflected.Len(); index++ {
			child := reflected.Index(index)
			if child.IsValid() && child.CanInterface() {
				result[index] = redactTraceValue(child.Interface(), key)
			}
		}
		return result
	case reflect.Float32, reflect.Float64:
		floatValue := reflected.Float()
		if math.IsNaN(floatValue) || math.IsInf(floatValue, 0) {
			return "<" + reflected.Type().String() + ">"
		}
		return value
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return value
	default:
		return "<" + traceFallbackTypeName(reflected.Type()) + ">"
	}
}

func traceFallbackTypeName(valueType reflect.Type) string {
	for valueType.Kind() == reflect.Pointer {
		valueType = valueType.Elem()
	}
	if valueType.Name() != "" {
		return valueType.Name()
	}
	return valueType.Kind().String()
}

func traceEnvInt(name string, fallback int) int {
	value, err := strconv.Atoi(os.Getenv(name))
	if err != nil {
		return fallback
	}
	return value
}
