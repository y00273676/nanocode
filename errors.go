package main

import "time"

// ErrorType 是可序列化的工具错误类别。
type ErrorType string

const (
	ErrorTypeTool           ErrorType = "tool_error"
	ErrorTypeFatal          ErrorType = "fatal"
	ErrorTypeRetryable      ErrorType = "retryable"
	ErrorTypeInternal       ErrorType = "internal_error"
	ErrorTypeRetryExhausted ErrorType = "retry_exhausted"
)

// ClassifiedError 暴露工具边界需要的结构化错误信息。
type ClassifiedError interface {
	error
	ToolErrorType() ErrorType
	ToolSuggestion() string
}

// ToolError 表示工具执行的结构化失败。
type ToolError struct {
	Type       ErrorType
	Message    string
	Suggestion string
}

func (e *ToolError) Error() string {
	if e == nil {
		return "tool error"
	}
	return e.Message
}

func (e *ToolError) ToolErrorType() ErrorType {
	if e == nil || e.Type == "" {
		return ErrorTypeTool
	}
	return e.Type
}

func (e *ToolError) ToolSuggestion() string {
	if e == nil {
		return ""
	}
	return e.Suggestion
}

// FatalError 表示不可重试的工具错误。
type FatalError struct {
	Cause *ToolError
}

func (e *FatalError) Error() string {
	if e == nil || e.Cause == nil {
		return "fatal error"
	}
	return e.Cause.Error()
}

func (e *FatalError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// RetryableError 表示可按策略重试的错误。
type RetryableError struct {
	Cause         *ToolError
	RetryAfter    time.Duration
	HasRetryAfter bool
}

func (e *RetryableError) Error() string {
	if e == nil || e.Cause == nil {
		return "retryable error"
	}
	return e.Cause.Error()
}

func (e *RetryableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// NewToolError 创建普通结构化工具错误。
func NewToolError(message string, errorType ErrorType, suggestion string) error {
	if errorType == "" {
		errorType = ErrorTypeTool
	}
	return &ToolError{Type: errorType, Message: message, Suggestion: suggestion}
}

// NewFatalError 创建不可重试错误。
func NewFatalError(message string, errorType ErrorType, suggestion string) error {
	if errorType == "" {
		errorType = ErrorTypeFatal
	}
	return &FatalError{Cause: &ToolError{Type: errorType, Message: message, Suggestion: suggestion}}
}

// NewRetryableError 创建可重试错误。
func NewRetryableError(
	message string,
	errorType ErrorType,
	suggestion string,
	retryAfter time.Duration,
	hasRetryAfter bool,
) error {
	if errorType == "" {
		errorType = ErrorTypeRetryable
	}
	return &RetryableError{
		Cause:         &ToolError{Type: errorType, Message: message, Suggestion: suggestion},
		RetryAfter:    retryAfter,
		HasRetryAfter: hasRetryAfter,
	}
}
