package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

var pythonJSONKeyPriority = []string{
	"error", "retryable", "type", "message", "suggestion", "metadata", "retries",
	"exit_code", "timed_out", "cancelled", "truncated", "output_chars", "os_isolation",
	"rolled_back", "attempts",
}

// Metadata 是协议边界允许的开放 JSON 对象。
type Metadata map[string]any

// ContentBlock 是 Messages API 的开放内容块。
type ContentBlock map[string]any

// ToolResult 是工具执行结果的统一内部表示。
type ToolResult struct {
	OK            bool
	Content       string
	ErrorType     ErrorType
	Retryable     bool
	Suggestion    string
	Metadata      Metadata
	ContentBlocks []ContentBlock
}

// SuccessResult 创建成功结果。
func SuccessResult(content string, metadata Metadata, blocks []ContentBlock) ToolResult {
	return ToolResult{
		OK:            true,
		Content:       content,
		Metadata:      cloneMetadata(metadata),
		ContentBlocks: cloneContentBlocks(blocks),
	}
}

// FatalResult 创建不可重试结果。
func FatalResult(
	errorType ErrorType,
	message string,
	suggestion string,
	metadata Metadata,
	blocks []ContentBlock,
) ToolResult {
	return ToolResult{
		Content:       message,
		ErrorType:     errorType,
		Suggestion:    suggestion,
		Metadata:      cloneMetadata(metadata),
		ContentBlocks: cloneContentBlocks(blocks),
	}
}

// RetryExhaustedResult 创建重试耗尽结果。
func RetryExhaustedResult(message string, attempts int) ToolResult {
	return ToolResult{
		Content:    message,
		ErrorType:  ErrorTypeRetryExhausted,
		Suggestion: "Check network or try again later",
		Metadata:   Metadata{"attempts": attempts},
	}
}

// IsFailure 报告结果是否失败。
func (r ToolResult) IsFailure() bool { return !r.OK }

// ToModelText 生成模型可消费的文本。
func (r ToolResult) ToModelText() (string, error) {
	if r.OK {
		rendered := r.Content
		if rendered == "" && len(r.ContentBlocks) > 0 {
			encoded, err := marshalPythonJSON(r.ContentBlocks)
			if err != nil {
				return "", fmt.Errorf("encoding tool content blocks: %w", err)
			}
			rendered = string(encoded)
		}
		if len(r.Metadata) > 0 {
			encoded, err := marshalPythonJSON(r.Metadata)
			if err != nil {
				return "", fmt.Errorf("encoding tool metadata: %w", err)
			}
			rendered += "\n(metadata: " + string(encoded) + ")"
		}
		return rendered, nil
	}

	payload := map[string]any{
		"error": true, "retryable": r.Retryable, "type": r.ErrorType, "message": r.Content,
	}
	if r.Suggestion != "" {
		payload["suggestion"] = r.Suggestion
	}
	if len(r.Metadata) > 0 {
		payload["metadata"] = r.Metadata
	}
	if r.ErrorType == ErrorTypeRetryExhausted {
		payload["retries"] = 3
	}
	encoded, err := marshalPythonJSON(payload)
	if err != nil {
		return "", fmt.Errorf("encoding tool failure: %w", err)
	}
	return string(encoded), nil
}

// marshalPythonJSON 保留 json.dumps(..., ensure_ascii=False) 的可观察空白和已知字段顺序。
func marshalPythonJSON(value any) ([]byte, error) {
	var output bytes.Buffer
	if err := writePythonJSON(&output, value); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func writePythonJSON(output *bytes.Buffer, value any) error {
	switch typed := value.(type) {
	case Metadata:
		return writePythonJSONObject(output, map[string]any(typed))
	case ContentBlock:
		return writePythonJSONObject(output, map[string]any(typed))
	case map[string]any:
		return writePythonJSONObject(output, typed)
	case []ContentBlock:
		output.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				output.WriteString(", ")
			}
			if err := writePythonJSON(output, item); err != nil {
				return err
			}
		}
		output.WriteByte(']')
		return nil
	case []any:
		output.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				output.WriteString(", ")
			}
			if err := writePythonJSON(output, item); err != nil {
				return err
			}
		}
		output.WriteByte(']')
		return nil
	case []byte:
		return fmt.Errorf("encoding JSON value: byte slices are not JSON values")
	default:
		reflected := reflect.ValueOf(value)
		if reflected.IsValid() {
			switch reflected.Kind() {
			case reflect.Map:
				if reflected.Type().Key().Kind() != reflect.String {
					return fmt.Errorf("encoding JSON object: key type %s is not string", reflected.Type().Key())
				}
				object := make(map[string]any, reflected.Len())
				iterator := reflected.MapRange()
				for iterator.Next() {
					object[iterator.Key().String()] = iterator.Value().Interface()
				}
				return writePythonJSONObject(output, object)
			case reflect.Slice, reflect.Array:
				output.WriteByte('[')
				for index := 0; index < reflected.Len(); index++ {
					if index > 0 {
						output.WriteString(", ")
					}
					if err := writePythonJSON(output, reflected.Index(index).Interface()); err != nil {
						return err
					}
				}
				output.WriteByte(']')
				return nil
			case reflect.Float32, reflect.Float64:
				floating := reflected.Float()
				switch {
				case math.IsNaN(floating):
					output.WriteString("NaN")
				case math.IsInf(floating, 1):
					output.WriteString("Infinity")
				case math.IsInf(floating, -1):
					output.WriteString("-Infinity")
				default:
					bits := 64
					if reflected.Kind() == reflect.Float32 {
						bits = 32
					}
					rendered := strconv.FormatFloat(floating, 'g', -1, bits)
					if !strings.ContainsAny(rendered, ".eE") {
						rendered += ".0"
					}
					output.WriteString(rendered)
				}
				return nil
			case reflect.Struct, reflect.Func, reflect.Chan, reflect.Complex64, reflect.Complex128, reflect.Pointer, reflect.UnsafePointer:
				return fmt.Errorf("encoding JSON value: %T is not a Python JSON value", value)
			}
		}
		var encoded bytes.Buffer
		encoder := json.NewEncoder(&encoded)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(value); err != nil {
			return err
		}
		rendered := bytes.TrimSuffix(encoded.Bytes(), []byte("\n"))
		rendered = bytes.ReplaceAll(rendered, []byte(`\u2028`), []byte("\u2028"))
		rendered = bytes.ReplaceAll(rendered, []byte(`\u2029`), []byte("\u2029"))
		output.Write(rendered)
		return nil
	}
}

func writePythonJSONObject(output *bytes.Buffer, value map[string]any) error {
	keys := make([]string, 0, len(value))
	seen := make(map[string]bool, len(value))
	for _, key := range pythonJSONKeyPriority {
		if _, found := value[key]; found {
			keys = append(keys, key)
			seen[key] = true
		}
	}
	remaining := make([]string, 0, len(value)-len(keys))
	for key := range value {
		if !seen[key] {
			remaining = append(remaining, key)
		}
	}
	slices.Sort(remaining)
	keys = append(keys, remaining...)
	output.WriteByte('{')
	for index, key := range keys {
		if index > 0 {
			output.WriteString(", ")
		}
		encodedKey, err := marshalPythonJSON(key)
		if err != nil {
			return err
		}
		output.Write(encodedKey)
		output.WriteString(": ")
		if err := writePythonJSON(output, value[key]); err != nil {
			return err
		}
	}
	output.WriteByte('}')
	return nil
}

// pythonJSONTruthy 保留 Python 对 JSON 值的真值判断，用于兼容开放协议字段。
func pythonJSONTruthy(value any) bool {
	if value == nil {
		return false
	}
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return typed != ""
	case json.Number:
		number, err := typed.Float64()
		return err != nil || number != 0
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return reflected.Int() != 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return reflected.Uint() != 0
	case reflect.Float32, reflect.Float64:
		return reflected.Float() != 0
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return reflected.Len() != 0
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Pointer:
		return !reflected.IsNil()
	default:
		return true
	}
}

// ToMessageContent 生成 Messages API tool_result content。
func (r ToolResult) ToMessageContent() (any, error) {
	if len(r.ContentBlocks) > 0 {
		return cloneContentBlocks(r.ContentBlocks), nil
	}
	return r.ToModelText()
}

// ToMessageBlock 生成完整 tool_result block。
func (r ToolResult) ToMessageBlock(toolUseID string) (map[string]any, error) {
	content, err := r.ToMessageContent()
	if err != nil {
		return nil, err
	}
	block := map[string]any{
		"type":        "tool_result",
		"tool_use_id": toolUseID,
		"content":     content,
	}
	if r.IsFailure() {
		block["is_error"] = true
	}
	return block, nil
}

// ParseToolResultText 解析历史文本和 JSON 工具结果。
func ParseToolResultText(text string) ToolResult {
	text = strings.TrimSpace(text)
	if text == "" {
		return SuccessResult("", nil, nil)
	}
	if strings.HasPrefix(text, "{") {
		var raw map[string]json.RawMessage
		if json.Unmarshal([]byte(text), &raw) == nil {
			var isError bool
			if value, ok := raw["error"]; ok && json.Unmarshal(value, &isError) == nil && isError {
				message := text
				if value, ok := raw["message"]; ok {
					_ = json.Unmarshal(value, &message)
				}
				errorType := "error"
				if value, ok := raw["type"]; ok {
					_ = json.Unmarshal(value, &errorType)
				}
				var retryable bool
				if value, ok := raw["retryable"]; ok {
					_ = json.Unmarshal(value, &retryable)
				}
				var metadata Metadata
				if value, ok := raw["metadata"]; ok {
					decoder := json.NewDecoder(strings.NewReader(string(value)))
					decoder.UseNumber()
					_ = decoder.Decode(&metadata)
				}
				return ToolResult{
					Content:    message,
					ErrorType:  ErrorType(errorType),
					Retryable:  retryable,
					Suggestion: decodeJSONString(raw["suggestion"]),
					Metadata:   cloneMetadata(metadata),
				}
			}
		}
	}
	if strings.HasPrefix(text, "error:") {
		return FatalResult("legacy_error", strings.TrimSpace(text[6:]), "", nil, nil)
	}
	return SuccessResult(text, nil, nil)
}

// ToolResultIsFailure 兼容文本、rich content 和完整 tool_result block。
func ToolResultIsFailure(content any) bool {
	switch value := content.(type) {
	case map[string]any:
		if isError, ok := value["is_error"].(bool); ok && isError {
			return true
		}
		return ToolResultIsFailure(value["content"])
	case []any:
		for _, item := range value {
			if ToolResultIsFailure(item) {
				return true
			}
		}
		return false
	case []ContentBlock:
		for _, item := range value {
			if ToolResultIsFailure(map[string]any(item)) {
				return true
			}
		}
		return false
	case nil:
		return false
	default:
		return ParseToolResultText(fmt.Sprint(value)).IsFailure()
	}
}

// FormatToolError 把传播中的 error 转为模型结果。
func FormatToolError(err error) ToolResult {
	var retryable *RetryableError
	if errors.As(err, &retryable) {
		return RetryExhaustedResult(retryable.Error(), 1)
	}
	var classified ClassifiedError
	if errors.As(err, &classified) {
		return FatalResult(
			classified.ToolErrorType(),
			classified.Error(),
			classified.ToolSuggestion(),
			nil,
			nil,
		)
	}
	return FatalResult(ErrorTypeInternal, fmt.Sprint(err), "Try a different approach", nil, nil)
}

func decodeJSONString(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

func cloneMetadata(source Metadata) Metadata {
	if len(source) == 0 {
		return nil
	}
	result := make(Metadata, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

func cloneContentBlocks(source []ContentBlock) []ContentBlock {
	if len(source) == 0 {
		return nil
	}
	result := make([]ContentBlock, len(source))
	for index, block := range source {
		copyBlock := make(ContentBlock, len(block))
		for key, value := range block {
			copyBlock[key] = value
		}
		result[index] = copyBlock
	}
	return result
}
