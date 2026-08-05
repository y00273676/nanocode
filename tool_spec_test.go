package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestToolSchemaLegacyParams(t *testing.T) {
	t.Parallel()
	tool := Tool{
		Name: "read", Description: "read a file",
		Params: []Param{
			{Name: "path", Type: "string", Description: "file path"},
			{Name: "limit", Type: "integer", Required: BoolPointer(false)},
		},
	}
	schema := tool.Schema()
	input := schema["input_schema"].(map[string]any)
	if got := input["required"]; !reflect.DeepEqual(got, []string{"path"}) {
		t.Fatalf("required = %#v", got)
	}
}

func TestToolInvoke(t *testing.T) {
	t.Parallel()
	want := ToolResult{OK: true, Content: "ok"}
	tool := Tool{Handler: func(args map[string]any) (ToolResult, error) {
		if args["name"] != "demo" {
			t.Fatalf("args = %#v", args)
		}
		return want, nil
	}}
	got, err := tool.Invoke(map[string]any{"name": "demo"})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Invoke() = %#v, %v", got, err)
	}
}

func TestValidateLegacyParams(t *testing.T) {
	t.Parallel()
	tool := Tool{Name: "legacy", Params: []Param{
		{Name: "name", Type: "string"},
		{Name: "verbose", Type: "boolean", Required: BoolPointer(false), Default: false},
		{Name: "limit", Type: "integer", Required: BoolPointer(false)},
	}}
	got, err := tool.ValidateArgs(map[string]any{"name": "demo", "extra": json.Number("1")})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"name": "demo", "verbose": false, "extra": json.Number("1")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ValidateArgs() = %#v, want %#v", got, want)
	}
	assertParameterError(t, tool, map[string]any{"name": json.Number("1")})
	assertParameterError(t, tool, []any{"not", "an", "object"})
}

func TestValidateRecursiveSchema(t *testing.T) {
	t.Parallel()
	tool := Tool{Name: "schema", InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mode":  map[string]any{"type": "string", "enum": []any{"fast", "safe"}},
			"limit": map[string]any{"type": "integer", "default": json.Number("3")},
			"jobs": map[string]any{
				"type": "array", "items": map[string]any{
					"type": "object", "properties": map[string]any{
						"kind": map[string]any{"type": []any{"string", "null"}, "enum": []any{"build", nil}},
					}, "required": []any{"kind"},
				},
			},
		},
		"required":             []any{"mode", "jobs"},
		"additionalProperties": false,
	}}
	got, err := tool.ValidateArgs(map[string]any{
		"mode": "fast",
		"jobs": []any{map[string]any{"kind": "build"}, map[string]any{"kind": nil}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got["limit"] != json.Number("3") {
		t.Fatalf("default limit = %#v", got["limit"])
	}
	assertParameterError(t, tool, map[string]any{"mode": "debug", "jobs": []any{}})
	assertParameterError(t, tool, map[string]any{"mode": "fast", "jobs": []any{map[string]any{"kind": "deploy"}}})
	assertParameterError(t, tool, map[string]any{"mode": "fast", "jobs": []any{}, "extra": true})
}

func TestValidateJSONNumberSemantics(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		schema  map[string]any
		value   any
		wantErr bool
	}{
		{"integer", map[string]any{"type": "integer"}, json.Number("42"), false},
		{"decimal is not integer", map[string]any{"type": "integer"}, json.Number("42.0"), true},
		{"decimal is number", map[string]any{"type": "number"}, json.Number("42.0"), false},
		{"bool is not integer", map[string]any{"type": "integer"}, true, true},
		{"bool differs from enum one", map[string]any{"enum": []any{json.Number("1")}}, true, true},
		{"numeric enum equality", map[string]any{"enum": []any{json.Number("1.0")}}, json.Number("1"), false},
		{"null", map[string]any{"type": "null"}, nil, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tool := Tool{Name: "number", InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"value": test.schema}, "required": []any{"value"},
			}}
			_, err := tool.ValidateArgs(map[string]any{"value": test.value})
			if (err != nil) != test.wantErr {
				t.Fatalf("ValidateArgs() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestValidateEnumAcceptsStringSlice(t *testing.T) {
	tool := Tool{Name: "enum", InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mode": map[string]any{"type": "string", "enum": []string{"fast", "safe"}},
		},
	}}
	if _, err := tool.ValidateArgs(map[string]any{"mode": "fast"}); err != nil {
		t.Fatalf("ValidateArgs() rejected []string enum: %v", err)
	}
}

func assertParameterError(t *testing.T, tool Tool, args any) {
	t.Helper()
	_, err := tool.ValidateArgs(args)
	if err == nil {
		t.Fatal("expected parameter error")
	}
	var fatal *FatalError
	if !errors.As(err, &fatal) {
		t.Fatalf("error = %T %v", err, err)
	}
}
