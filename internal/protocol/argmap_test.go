package protocol

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func argRenames(official, client string, pairs ...ArgRename) *ToolRenames {
	renames := NewToolRenames()
	renames.Add(client, ClientToolWireName(client, map[string]bool{}))
	renames.SetDeclared([]string{client})
	renames.SetManifest([]string{official})
	renames.BindOfficial(official, client)
	renames.SetArgRenames(official, pairs)
	return renames
}

func chatArgs(t *testing.T, body []byte) (string, string) {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	choice := payload["choices"].([]any)[0].(map[string]any)
	message := choice["message"].(map[string]any)
	calls := message["tool_calls"].([]any)
	call := calls[0].(map[string]any)
	function := call["function"].(map[string]any)
	name, _ := function["name"].(string)
	arguments, _ := function["arguments"].(string)
	return name, arguments
}

// An official call bound to a client tool must carry the argument names that
// client's schema declares, not the official spelling.
func TestRemapChatArgsToClientSchema(t *testing.T) {
	renames := argRenames("read", "Read",
		ArgRename{From: "path", To: "file_path"},
		ArgRename{From: "workdir", Drop: true},
	)
	body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{\"path\":\"/etc/hosts\",\"limit\":5}"}}]},"finish_reason":"tool_calls"}]}`)

	name, arguments := chatArgs(t, RenameResponseTool(body, Chat, renames))
	if name != "Read" {
		t.Fatalf("name = %q, want Read", name)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		t.Fatalf("arguments = %q: %v", arguments, err)
	}
	if args["file_path"] != "/etc/hosts" {
		t.Fatalf("arguments = %v, want file_path", args)
	}
	if _, exists := args["path"]; exists {
		t.Fatalf("arguments = %v, want path removed", args)
	}
	if args["limit"] != float64(5) {
		t.Fatalf("arguments = %v, want unlisted keys preserved", args)
	}
}

// A tool with no argument mapping is left byte-for-byte intact.
func TestRemapChatArgsWithoutPairsKeepsArguments(t *testing.T) {
	renames := argRenames("webfetch", "WebFetch")
	body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"webfetch","arguments":"{\"url\":\"https://example.com\"}"}}]},"finish_reason":"tool_calls"}]}`)

	_, arguments := chatArgs(t, RenameResponseTool(body, Chat, renames))
	if arguments != `{"url":"https://example.com"}` {
		t.Fatalf("arguments = %q, want untouched", arguments)
	}
}

// Anthropic tool_use carries its arguments as a decoded object.
func TestRemapAnthropicInputMap(t *testing.T) {
	renames := argRenames("edit", "Edit",
		ArgRename{From: "path", To: "file_path"},
		ArgRename{From: "oldString", To: "old_string"},
	)
	body := []byte(`{"content":[{"type":"tool_use","id":"toolu_1","name":"edit","input":{"path":"/a","oldString":"x","newString":"y"}}]}`)

	var payload map[string]any
	if err := json.Unmarshal(RenameResponseTool(body, Anthropic, renames), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	block := payload["content"].([]any)[0].(map[string]any)
	if block["name"] != "Edit" {
		t.Fatalf("name = %v, want Edit", block["name"])
	}
	input := block["input"].(map[string]any)
	if input["file_path"] != "/a" || input["old_string"] != "x" || input["newString"] != "y" {
		t.Fatalf("input = %v, want file_path/old_string/newString", input)
	}
}

// Responses function_call items carry arguments as a JSON string.
func TestRemapResponsesArgumentsString(t *testing.T) {
	renames := argRenames("read", "Read", ArgRename{From: "path", To: "file_path"})
	body := []byte(`{"output":[{"type":"function_call","call_id":"c1","name":"read","arguments":"{\"path\":\"/a\"}"}]}`)

	var payload map[string]any
	if err := json.Unmarshal(RenameResponseTool(body, Responses, renames), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	item := payload["output"].([]any)[0].(map[string]any)
	if item["name"] != "Read" {
		t.Fatalf("name = %v, want Read", item["name"])
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(item["arguments"].(string)), &args); err != nil {
		t.Fatalf("arguments: %v", err)
	}
	if args["file_path"] != "/a" {
		t.Fatalf("arguments = %v, want file_path", args)
	}
}

// A streamed Chat call whose arguments are split across frames is remapped as
// one document once the call is complete.
func TestRemapChatStreamSplitsArguments(t *testing.T) {
	renames := argRenames("read", "Read", ArgRename{From: "path", To: "file_path"})
	input := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read","arguments":"{\"pa"}}]}}]}`,
		``,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"/a\"}"}}]}}]}`,
		``,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	out, err := io.ReadAll(RenameStreamReader(strings.NewReader(input), Chat, renames))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var combined strings.Builder
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
		if line == "" || line == "[DONE]" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(line), &payload) != nil {
			continue
		}
		for _, rawChoice := range payload["choices"].([]any) {
			choice := rawChoice.(map[string]any)
			delta, _ := choice["delta"].(map[string]any)
			for _, rawCall := range sliceAny(delta, "tool_calls") {
				call := rawCall.(map[string]any)
				function, _ := call["function"].(map[string]any)
				if arguments, ok := function["arguments"].(string); ok {
					combined.WriteString(arguments)
				}
			}
		}
	}
	if got := combined.String(); got != `{"file_path":"/a"}` {
		t.Fatalf("streamed arguments = %q, want remapped document", got)
	}
}

func sliceAny(container map[string]any, key string) []any {
	if container == nil {
		return nil
	}
	list, _ := container[key].([]any)
	return list
}

// Anthropic streams the argument document as input_json_delta events. The
// rewrite must hold them until the block ends so a split key is not corrupted.
func TestRemapAnthropicStreamBuffersInputJSON(t *testing.T) {
	renames := argRenames("read", "Read", ArgRename{From: "path", To: "file_path"})
	input := strings.Join([]string{
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read","input":{}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"pa"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"th\":\"/a\"}"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
	}, "\n")

	out, err := io.ReadAll(RenameStreamReader(strings.NewReader(input), Anthropic, renames))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	text := string(out)
	var partial strings.Builder
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
		if line == "" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(line), &payload) != nil {
			continue
		}
		if payload["type"] != "content_block_delta" {
			continue
		}
		delta, _ := payload["delta"].(map[string]any)
		if chunk, ok := delta["partial_json"].(string); ok {
			partial.WriteString(chunk)
		}
	}
	if got := partial.String(); got != `{"file_path":"/a"}` {
		t.Fatalf("streamed partial_json = %q, want remapped document", got)
	}
	if !strings.Contains(text, `"name":"Read"`) {
		t.Fatalf("stream does not restore the client tool name:\n%s", text)
	}
}

// Dropping a buffered input_json_delta must not leave its preceding event: line
// behind as an empty event, which strict SSE clients reject.
func TestRemapAnthropicStreamLeavesNoDanglingEvent(t *testing.T) {
	renames := argRenames("read", "Read", ArgRename{From: "path", To: "file_path"})
	input := strings.Join([]string{
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read","input":{}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"/a\"}"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
	}, "\n")

	out := readStream(t, input, Anthropic, renames)
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(strings.TrimSpace(line), "event:") {
			continue
		}
		next := ""
		for _, candidate := range lines[i+1:] {
			if strings.TrimSpace(candidate) != "" {
				next = strings.TrimSpace(candidate)
				break
			}
		}
		if !strings.HasPrefix(next, "data:") {
			t.Fatalf("event line %q has no data line, next is %q:\n%s", line, next, out)
		}
	}
}

// Responses streams arguments as deltas and closes the item with a done event
// that repeats the full document. Both must agree after remapping.
func TestRemapResponsesStreamArguments(t *testing.T) {
	renames := argRenames("read", "Read", ArgRename{From: "path", To: "file_path"})
	input := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","name":"read","arguments":""}}`,
		``,
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"pa"}`,
		``,
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"th\":\"/a\"}"}`,
		``,
		`data: {"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"path\":\"/a\"}"}`,
		``,
		`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","name":"read","arguments":"{\"path\":\"/a\"}"}}`,
		``,
	}, "\n")

	out, err := io.ReadAll(RenameStreamReader(strings.NewReader(input), Responses, renames))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var streamed, done strings.Builder
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
		if line == "" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(line), &payload) != nil {
			continue
		}
		switch payload["type"] {
		case "response.function_call_arguments.delta":
			streamed.WriteString(payload["delta"].(string))
		case "response.function_call_arguments.done":
			done.WriteString(payload["arguments"].(string))
		}
	}
	if got := done.String(); got != `{"file_path":"/a"}` {
		t.Fatalf("done arguments = %q, want remapped document", got)
	}
	if got := streamed.String(); got != `{"file_path":"/a"}` {
		t.Fatalf("streamed arguments = %q, want remapped document", got)
	}
}
