package providers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/jayyao97/zotigo/core/tools"
)

// ToolAllowsEmptyObjectInput reports whether a tool's JSON schema accepts an
// empty JSON object ({}) as valid input: type is "object" (or omitted) and no
// properties are listed as required.
func ToolAllowsEmptyObjectInput(tool tools.Tool) bool {
	if tool == nil {
		return false
	}
	schema := tool.Schema()
	if schema == nil {
		return true
	}
	schemaMap, ok := schema.(map[string]any)
	if !ok {
		b, err := json.Marshal(schema)
		if err != nil {
			return false
		}
		if err := json.Unmarshal(b, &schemaMap); err != nil {
			return false
		}
	}
	if schemaMap == nil {
		return true
	}
	if typ, ok := schemaMap["type"].(string); ok && typ != "" && typ != "object" {
		return false
	}
	switch req := schemaMap["required"].(type) {
	case nil:
		return true
	case []string:
		return len(req) == 0
	case []any:
		return len(req) == 0
	default:
		return false
	}
}

// NormalizeToolCallArguments returns "{}" when a completed tool call carries
// empty/whitespace-only arguments and the tool schema permits an empty object.
// Any non-empty argument string (valid or invalid) and any tool with required
// parameters is returned unchanged so validation errors surface accurately.
func NormalizeToolCallArguments(raw string, tool tools.Tool) string {
	if strings.TrimSpace(raw) == "" && ToolAllowsEmptyObjectInput(tool) {
		return "{}"
	}
	return raw
}

// ParseToolCallInputObject decodes a persisted tool call's argument JSON into a
// non-nil JSON object map for provider APIs (such as Anthropic Messages) that
// require tool_use.input to be a JSON object.
//
// For legacy sessions where a zero-argument call was persisted as "", an empty
// argument string is normalized to an empty object when the tool schema permits
// empty object input. Missing required parameters, truncated JSON, trailing
// tokens, null, arrays, or scalar values return a descriptive error identifying
// the tool call.
func ParseToolCallInputObject(callID, toolName, raw string, tool tools.Tool) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if ToolAllowsEmptyObjectInput(tool) {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("tool call %q (%s): empty arguments are not allowed for this tool", callID, toolName)
	}

	dec := json.NewDecoder(bytes.NewBufferString(trimmed))
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, fmt.Errorf("tool call %q (%s): invalid JSON arguments: %w", callID, toolName, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("tool call %q (%s): invalid JSON arguments: unexpected trailing data", callID, toolName)
	}
	obj, ok := value.(map[string]any)
	if !ok || obj == nil {
		return nil, fmt.Errorf("tool call %q (%s): tool arguments must be a JSON object, got %T", callID, toolName, value)
	}
	return obj, nil
}
