package builtin

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Tool calls written as text.
//
// The chat-completions protocol returns tool calls in a field of their own.
// Models served by local runtimes do not always manage that: when the
// runtime's template does not recognise what the model produced (several
// calls at once is the usual trigger), the calls arrive as the text of the
// answer instead, in one of a handful of shapes:
//
//	{"name": "read_file", "parameters": {"path": "go.mod"}}
//	[{"name": "write_file", "arguments": {...}}, {"name": "read_file", ...}]
//	["{\"name\": \"write_file\", ...}", "{\"name\": \"read_file\", ...}"]
//	<tool_call>{"name": "read_file", "arguments": {...}}</tool_call>
//
// Left alone, the turn ends with that JSON as its "answer" and nothing is
// done. recoverTextToolCalls reads such an answer back into tool calls.
//
// It is deliberately narrow. The whole answer must be tool calls and
// nothing else, every call must name a tool that was offered in this very
// request, and a call may carry nothing but a name and its arguments. An
// answer that talks about a tool call, or shows one as an example inside
// prose, is not touched. A recovered call is an ordinary tool call from
// there on: it passes the permissions gate and the sentinel like any other.

const (
	maxTextToolCallBytes = 256 * 1024
	maxTextToolCalls     = 16
)

// textCallWrappers are markers runtimes and chat templates put around tool
// calls; they carry no content of their own.
var textCallWrappers = []string{"```json", "```", "<tool_call>", "</tool_call>", "<|python_tag|>", "[TOOL_CALLS]"}

// recoverTextToolCalls returns the tool calls an answer consists of, or nil
// when the answer is anything else.
func recoverTextToolCalls(content string, tools []nebiusToolSpec) []nebiusToolCall {
	text := strings.TrimSpace(content)
	if text == "" || len(text) > maxTextToolCallBytes || len(tools) == 0 || !strings.Contains(text, "{") {
		return nil
	}
	offered := make(map[string]bool, len(tools))
	for _, t := range tools {
		offered[t.Function.Name] = true
	}
	for _, w := range textCallWrappers {
		text = strings.ReplaceAll(text, w, " ")
	}
	text = strings.TrimSpace(text)

	var objects []map[string]json.RawMessage
	var whole any
	if json.Unmarshal([]byte(text), &whole) == nil {
		var ok bool
		if objects, ok = textCallObjects(whole, 0); !ok {
			return nil
		}
	} else {
		// Not one JSON document: several objects side by side, or a list
		// whose quoting the model got wrong. Take the objects and require
		// that only list punctuation is left between them.
		var rest string
		objects, rest = scanJSONObjects(text)
		if strings.Trim(rest, "[],\"' \t\r\n") != "" {
			return nil
		}
	}
	if len(objects) == 0 || len(objects) > maxTextToolCalls {
		return nil
	}
	calls := make([]nebiusToolCall, 0, len(objects))
	for i, obj := range objects {
		name, args, ok := textCallFields(obj)
		if !ok || !offered[name] {
			return nil
		}
		call := nebiusToolCall{ID: fmt.Sprintf("call_text_%d", i+1), Type: "function"}
		call.Function.Name = name
		call.Function.Arguments = args
		calls = append(calls, call)
	}
	return calls
}

// textCallObjects flattens a parsed answer into the objects it holds: one
// object, a list of objects, or either of those encoded once more as a
// string. ok is false as soon as anything else turns up.
func textCallObjects(v any, depth int) ([]map[string]json.RawMessage, bool) {
	if depth > 3 {
		return nil, false
	}
	switch t := v.(type) {
	case map[string]any:
		raw, err := json.Marshal(t)
		if err != nil {
			return nil, false
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return nil, false
		}
		return []map[string]json.RawMessage{obj}, true
	case []any:
		var out []map[string]json.RawMessage
		for _, el := range t {
			objs, ok := textCallObjects(el, depth+1)
			if !ok {
				return nil, false
			}
			out = append(out, objs...)
		}
		return out, true
	case string:
		var inner any
		if json.Unmarshal([]byte(strings.TrimSpace(t)), &inner) != nil {
			return nil, false
		}
		if _, isString := inner.(string); isString {
			return nil, false
		}
		return textCallObjects(inner, depth+1)
	}
	return nil, false
}

// scanJSONObjects cuts every top-level {...} out of text that parses as a
// JSON object and returns them with whatever text was left around them. A
// brace group that does not parse stays in the remainder.
func scanJSONObjects(text string) (objects []map[string]json.RawMessage, rest string) {
	var remainder strings.Builder
	for i := 0; i < len(text); {
		if text[i] != '{' {
			remainder.WriteByte(text[i])
			i++
			continue
		}
		end := matchingBrace(text, i)
		var obj map[string]json.RawMessage
		if end < 0 || json.Unmarshal([]byte(text[i:end+1]), &obj) != nil {
			remainder.WriteByte(text[i])
			i++
			continue
		}
		objects = append(objects, obj)
		i = end + 1
	}
	return objects, remainder.String()
}

// matchingBrace returns the index of the brace that closes the one at
// start, skipping braces inside JSON strings; -1 when there is none.
func matchingBrace(text string, start int) int {
	depth, inString, escaped := 0, false, false
	for i := start; i < len(text); i++ {
		c := text[i]
		switch {
		case escaped:
			escaped = false
		case inString:
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
		case c == '"':
			inString = true
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// textCallFields reads one object as a tool call: a name and its arguments
// under "parameters" or "arguments", flat or wrapped in "function" as the
// protocol's own tool_calls are. Any other key means the object is
// something else.
func textCallFields(obj map[string]json.RawMessage) (name, args string, ok bool) {
	if fn, has := obj["function"]; has {
		for k := range obj {
			if k != "function" && k != "type" && k != "id" {
				return "", "", false
			}
		}
		var inner map[string]json.RawMessage
		if json.Unmarshal(fn, &inner) != nil {
			return "", "", false
		}
		obj = inner
	}
	var rawArgs json.RawMessage
	for k, v := range obj {
		switch k {
		case "name":
			if json.Unmarshal(v, &name) != nil {
				return "", "", false
			}
		case "parameters", "arguments":
			if rawArgs != nil {
				return "", "", false
			}
			rawArgs = v
		case "type", "id":
		default:
			return "", "", false
		}
	}
	if strings.TrimSpace(name) == "" {
		return "", "", false
	}
	args = "{}"
	if rawArgs != nil {
		var asString string
		if json.Unmarshal(rawArgs, &asString) == nil {
			// Arguments encoded as a string, the way the protocol does it.
			rawArgs = json.RawMessage(strings.TrimSpace(asString))
		}
		var asObject map[string]json.RawMessage
		if json.Unmarshal(rawArgs, &asObject) != nil {
			return "", "", false
		}
		if asObject != nil {
			args = string(rawArgs)
		}
	}
	return name, args, true
}
