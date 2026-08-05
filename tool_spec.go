package main

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

const (
	BackendBuiltin = "builtin"
	BackendSkill   = "skill"
	BackendMCP     = "mcp"

	ToolCategoryShell = "shell"
	ToolCategoryFile  = "file"
	ToolCategoryRead  = "read"
	ToolCategoryMCP   = "mcp"
	ToolCategorySkill = "skill"
)

// HookBinding 声明工具应触发的 hook 事件。
type HookBinding struct {
	Event        string
	MatchArg     string
	MatchLiteral string
}

// Param 定义传统工具参数。Required 为 nil 时默认必填。
type Param struct {
	Name        string
	Type        string
	Description string
	Required    *bool
	Default     any
}

// BoolPointer 返回 bool 指针，用于显式声明 Param.Required。
func BoolPointer(value bool) *bool {
	return &value
}

// SideEffectMetadata 描述工具的读写参数与外部副作用。
type SideEffectMetadata struct {
	ReadArgs    []string
	WriteArgs   []string
	Mutating    bool
	External    bool
	Network     bool
	Description string
}

// ToolHandler 执行工具并返回统一结果。
type ToolHandler func(map[string]any) (ToolResult, error)

// Tool 定义工具 schema、hook、副作用和可选处理函数。
type Tool struct {
	Name         string
	Description  string
	Params       []Param
	InputSchema  map[string]any
	Handler      ToolHandler
	Category     string
	BackendKey   string
	ParallelSafe bool
	SideEffects  SideEffectMetadata
	BeforeHooks  []HookBinding
	AfterHooks   []HookBinding
}

// Schema 生成 Messages API 兼容的工具 schema。
func (t Tool) Schema() map[string]any {
	if t.InputSchema != nil {
		return map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": t.InputSchema,
		}
	}

	properties := make(map[string]any, len(t.Params))
	required := make([]string, 0, len(t.Params))
	for _, param := range t.Params {
		property := map[string]any{"type": param.Type}
		if param.Description != "" {
			property["description"] = param.Description
		}
		properties[param.Name] = property
		if param.Required == nil || *param.Required {
			required = append(required, param.Name)
		}
	}
	return map[string]any{
		"name":        t.Name,
		"description": t.Description,
		"input_schema": map[string]any{
			"type":       "object",
			"properties": properties,
			"required":   required,
		},
	}
}

// Invoke 执行工具处理函数。
func (t Tool) Invoke(args map[string]any) (ToolResult, error) {
	if t.Handler == nil {
		return ToolResult{}, NewFatalError(
			fmt.Sprintf("tool %s has no handler", t.Name),
			ErrorType("tool_error"),
			"",
		)
	}
	return t.Handler(args)
}

// ValidateArgs 校验工具参数，并补上已声明的默认值。
func (t Tool) ValidateArgs(args any) (map[string]any, error) {
	object, ok := args.(map[string]any)
	if !ok {
		return nil, parameterError(fmt.Sprintf("tool %s input must be an object", t.Name))
	}
	if t.InputSchema != nil {
		validated, err := validateSchema(object, t.InputSchema, t.Name+".input")
		if err != nil {
			return nil, err
		}
		return validated.(map[string]any), nil
	}

	validated := cloneObject(object)
	for _, param := range t.Params {
		value, exists := validated[param.Name]
		if !exists {
			if param.Required == nil || *param.Required {
				return nil, parameterError("missing required parameter: " + param.Name)
			}
			if param.Default != nil {
				validated[param.Name] = param.Default
			}
			continue
		}
		if !matchesType(value, param.Type) {
			return nil, parameterError(fmt.Sprintf("parameter %s must be %s", param.Name, param.Type))
		}
	}
	return validated, nil
}

func parameterError(message string) error {
	return NewFatalError(message, ErrorType("parameter_error"), "")
}

func cloneObject(value map[string]any) map[string]any {
	result := make(map[string]any, len(value))
	for key, item := range value {
		result[key] = item
	}
	return result
}

func matchesType(value any, expected any) bool {
	switch typeName := expected.(type) {
	case string:
		return matchesNamedType(value, typeName)
	case []any:
		for _, member := range typeName {
			if name, ok := member.(string); ok && matchesNamedType(value, name) {
				return true
			}
		}
	case []string:
		for _, member := range typeName {
			if matchesNamedType(value, member) {
				return true
			}
		}
	}
	return false
}

func matchesNamedType(value any, typeName string) bool {
	switch typeName {
	case "string":
		_, ok := value.(string)
		return ok
	case "integer":
		return isJSONInteger(value)
	case "number":
		return isJSONNumber(value)
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "null":
		return value == nil
	default:
		return true
	}
}

func isJSONInteger(value any) bool {
	switch number := value.(type) {
	case json.Number:
		return validJSONNumber(string(number)) && !strings.ContainsAny(string(number), ".eE")
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	default:
		return false
	}
}

func isJSONNumber(value any) bool {
	switch number := value.(type) {
	case json.Number:
		return validJSONNumber(string(number))
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float32:
		return !math.IsNaN(float64(number)) && !math.IsInf(float64(number), 0)
	case float64:
		return !math.IsNaN(number) && !math.IsInf(number, 0)
	default:
		return false
	}
}

func validJSONNumber(number string) bool {
	if number == "" || !json.Valid([]byte(number)) {
		return false
	}
	first := number[0]
	return first == '-' || first >= '0' && first <= '9'
}

func validateSchema(value any, schema map[string]any, path string) (any, error) {
	if expected, exists := schema["type"]; exists && hasExpectedType(expected) && !matchesType(value, expected) {
		return nil, parameterError(fmt.Sprintf("parameter %s must be %v", path, expected))
	}
	if choices, exists := schema["enum"]; exists {
		values, ok := jsonValueList(choices)
		if !ok || !containsJSONValue(values, value) {
			return nil, parameterError(fmt.Sprintf("parameter %s must be one of %v", path, choices))
		}
	}

	if object, ok := value.(map[string]any); ok {
		result := cloneObject(object)
		properties, _ := schema["properties"].(map[string]any)
		for _, name := range stringList(schema["required"]) {
			if _, exists := result[name]; !exists {
				return nil, parameterError("missing required parameter: " + path + "." + name)
			}
		}
		for name, rawChild := range properties {
			child, ok := rawChild.(map[string]any)
			if !ok {
				continue
			}
			item, exists := result[name]
			if !exists {
				if defaultValue, hasDefault := child["default"]; hasDefault {
					result[name] = defaultValue
				}
				continue
			}
			validated, err := validateSchema(item, child, path+"."+name)
			if err != nil {
				return nil, err
			}
			result[name] = validated
		}
		if additional, exists := schema["additionalProperties"]; exists && additional == false {
			unknown := make([]string, 0)
			for name := range result {
				if _, exists := properties[name]; !exists {
					unknown = append(unknown, name)
				}
			}
			if len(unknown) > 0 {
				slices.Sort(unknown)
				return nil, parameterError("unknown parameter: " + path + "." + unknown[0])
			}
		}
		return result, nil
	}

	if array, ok := value.([]any); ok {
		items, ok := schema["items"].(map[string]any)
		if !ok {
			return array, nil
		}
		result := make([]any, len(array))
		for index, item := range array {
			validated, err := validateSchema(item, items, fmt.Sprintf("%s[%d]", path, index))
			if err != nil {
				return nil, err
			}
			result[index] = validated
		}
		return result, nil
	}
	return value, nil
}

func jsonValueList(value any) ([]any, bool) {
	switch values := value.(type) {
	case []any:
		return values, true
	case []string:
		result := make([]any, len(values))
		for index, item := range values {
			result[index] = item
		}
		return result, true
	default:
		return nil, false
	}
}

func hasExpectedType(expected any) bool {
	switch value := expected.(type) {
	case nil:
		return false
	case string:
		return value != ""
	case []any:
		return len(value) != 0
	case []string:
		return len(value) != 0
	default:
		return true
	}
}

func stringList(value any) []string {
	switch values := value.(type) {
	case []string:
		return values
	case []any:
		result := make([]string, 0, len(values))
		for _, item := range values {
			if text, ok := item.(string); ok {
				result = append(result, text)
			}
		}
		return result
	default:
		return nil
	}
}

func containsJSONValue(choices []any, value any) bool {
	for _, choice := range choices {
		if jsonValuesEqual(value, choice) {
			return true
		}
	}
	return false
}

func jsonValuesEqual(left, right any) bool {
	if _, ok := left.(bool); ok {
		return reflect.TypeOf(left) == reflect.TypeOf(right) && left == right
	}
	if _, ok := right.(bool); ok {
		return false
	}
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if isJSONNumber(left) || isJSONNumber(right) {
		if !isJSONNumber(left) || !isJSONNumber(right) {
			return false
		}
		leftNumber, leftOK := canonicalJSONNumber(left)
		rightNumber, rightOK := canonicalJSONNumber(right)
		return leftOK && rightOK && leftNumber == rightNumber
	}
	leftArray, leftIsArray := left.([]any)
	rightArray, rightIsArray := right.([]any)
	if leftIsArray || rightIsArray {
		if !leftIsArray || !rightIsArray || len(leftArray) != len(rightArray) {
			return false
		}
		for index := range leftArray {
			if !jsonValuesEqual(leftArray[index], rightArray[index]) {
				return false
			}
		}
		return true
	}
	leftObject, leftIsObject := left.(map[string]any)
	rightObject, rightIsObject := right.(map[string]any)
	if leftIsObject || rightIsObject {
		if !leftIsObject || !rightIsObject || len(leftObject) != len(rightObject) {
			return false
		}
		for key, item := range leftObject {
			other, exists := rightObject[key]
			if !exists || !jsonValuesEqual(item, other) {
				return false
			}
		}
		return true
	}
	return reflect.TypeOf(left) == reflect.TypeOf(right) && reflect.DeepEqual(left, right)
}

func canonicalJSONNumber(value any) (string, bool) {
	var text string
	switch number := value.(type) {
	case json.Number:
		if !validJSONNumber(string(number)) {
			return "", false
		}
		text = string(number)
	case float32:
		text = strconv.FormatFloat(float64(number), 'g', -1, 32)
	case float64:
		text = strconv.FormatFloat(number, 'g', -1, 64)
	case int:
		text = strconv.FormatInt(int64(number), 10)
	case int8:
		text = strconv.FormatInt(int64(number), 10)
	case int16:
		text = strconv.FormatInt(int64(number), 10)
	case int32:
		text = strconv.FormatInt(int64(number), 10)
	case int64:
		text = strconv.FormatInt(number, 10)
	case uint:
		text = strconv.FormatUint(uint64(number), 10)
	case uint8:
		text = strconv.FormatUint(uint64(number), 10)
	case uint16:
		text = strconv.FormatUint(uint64(number), 10)
	case uint32:
		text = strconv.FormatUint(uint64(number), 10)
	case uint64:
		text = strconv.FormatUint(number, 10)
	default:
		return "", false
	}
	return canonicalDecimalText(text)
}

func canonicalDecimalText(text string) (string, bool) {
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign = "-"
		text = text[1:]
	}
	exponent := new(big.Int)
	if index := strings.IndexAny(text, "eE"); index >= 0 {
		if _, ok := exponent.SetString(text[index+1:], 10); !ok {
			return "", false
		}
		text = text[:index]
	}
	fractionDigits := 0
	if index := strings.IndexByte(text, '.'); index >= 0 {
		fractionDigits = len(text) - index - 1
		text = text[:index] + text[index+1:]
	}
	text = strings.TrimLeft(text, "0")
	if text == "" {
		return "0", true
	}
	trailingZeros := len(text) - len(strings.TrimRight(text, "0"))
	text = strings.TrimRight(text, "0")
	exponent.Sub(exponent, big.NewInt(int64(fractionDigits)))
	exponent.Add(exponent, big.NewInt(int64(trailingZeros)))
	return sign + text + "e" + exponent.String(), true
}
