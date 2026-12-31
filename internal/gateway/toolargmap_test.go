package gateway

import (
	"encoding/json"
	"testing"

	"opencode2api/internal/config"
	wire "opencode2api/internal/protocol"
)

func chatTool(name string, props ...string) map[string]any {
	properties := map[string]any{}
	for _, prop := range props {
		properties[prop] = map[string]any{"type": "string"}
	}
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        name,
			"description": name,
			"parameters": map[string]any{
				"type":       "object",
				"properties": properties,
			},
		},
	}
}

func shapedChat(t *testing.T, tools ...map[string]any) *wire.ToolRenames {
	t.Helper()
	return shapedChatLane(t, false, tools...)
}

func shapedChatLane(t *testing.T, v1 bool, tools ...map[string]any) *wire.ToolRenames {
	t.Helper()
	items := make([]any, 0, len(tools))
	for _, tool := range tools {
		items = append(items, tool)
	}
	body := map[string]any{
		"model":    "x",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools":    items,
	}
	renames, ok := renameAndCompleteTools(body, wire.Chat, v1, "")
	if !ok {
		t.Fatal("shaping failed")
	}
	return renames
}

func hasRename(pairs []wire.ArgRename, from, to string, drop bool) bool {
	for _, pair := range pairs {
		if pair.From == from && pair.To == to && pair.Drop == drop {
			return true
		}
	}
	return false
}

// A client tool whose schema spells the file path the Claude Code way must get
// the official path renamed on the reply, not merely the tool name.
func TestArgRemapReadToClientSchema(t *testing.T) {
	renames := shapedChat(t, chatTool("Read", "file_path", "limit", "offset"))
	if !hasRename(renames.ArgRenames("read"), "path", "file_path", false) {
		t.Fatalf("read arg renames = %+v, want path→file_path", renames.ArgRenames("read"))
	}
}

// A schema that already uses the official spelling must not be rewritten.
func TestArgRemapSkipsMatchingSchema(t *testing.T) {
	renames := shapedChat(t, chatTool("Read", "path", "limit", "offset"))
	if pairs := renames.ArgRenames("read"); len(pairs) != 0 {
		t.Fatalf("read arg renames = %+v, want none", pairs)
	}
}

// The v1 lane appends 1.x official schemas while OpenCode 2.x clients declare
// 2.x schemas. Every bound tool must target the client's argument spelling,
// and an official-only key the client has no slot for must be dropped.
func TestV1ArgRemapToOpenCode2Schema(t *testing.T) {
	renames := shapedChatLane(t, true,
		chatTool("skill", "id"),
		chatTool("read", "path", "limit", "offset"),
		chatTool("write", "path", "content"),
		chatTool("edit", "path", "oldString", "newString", "replaceAll"),
		chatTool("subagent", "agent", "description", "prompt", "sessionID"),
		chatTool("websearch", "query"),
	)
	cases := []struct {
		official string
		from     string
		to       string
		drop     bool
	}{
		{"skill", "name", "id", false},
		{"read", "filePath", "path", false},
		{"write", "filePath", "path", false},
		{"edit", "filePath", "path", false},
		{"task", "subagent_type", "agent", false},
		{"task", "task_id", "sessionID", false},
		{"task", "command", "", true},
		{"websearch", "numResults", "", true},
		{"websearch", "livecrawl", "", true},
	}
	for _, tc := range cases {
		if !hasRename(renames.ArgRenames(tc.official), tc.from, tc.to, tc.drop) {
			t.Fatalf("%s arg renames = %+v, want %s→%s drop=%v", tc.official, renames.ArgRenames(tc.official), tc.from, tc.to, tc.drop)
		}
	}
}

// A v1 skill call must reach an OpenCode 2.x client with the id key its
// schema requires, not the official name key.
func TestV1ArgRemapSkillNameToIDResponse(t *testing.T) {
	renames := shapedChatLane(t, true, chatTool("skill", "id"))
	if client, ok := renames.Official("skill"); !ok || client != "skill" {
		t.Fatalf("official skill bound to %q (%v), want skill", client, ok)
	}
	response := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"skill","arguments":"{\"name\":\"research\"}"}}]},"finish_reason":"tool_calls"}]}`)
	out := wire.RenameResponseTool(response, wire.Chat, renames)
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	call := payload["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	function := call["function"].(map[string]any)
	if function["name"] != "skill" {
		t.Fatalf("name = %v, want skill", function["name"])
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(function["arguments"].(string)), &args); err != nil {
		t.Fatalf("arguments: %v", err)
	}
	if args["id"] != "research" {
		t.Fatalf("arguments = %v, want id=research", args)
	}
	if _, exists := args["name"]; exists {
		t.Fatalf("arguments = %v, want name removed", args)
	}
}

// The edit tool carries three camelCase keys the client spells with underscores.
func TestArgRemapEditResult(t *testing.T) {
	renames := shapedChat(t, chatTool("Edit", "file_path", "old_string", "new_string", "replace_all"))
	pairs := renames.ArgRenames("edit")
	for _, want := range [][2]string{
		{"path", "file_path"},
		{"oldString", "old_string"},
		{"newString", "new_string"},
		{"replaceAll", "replace_all"},
	} {
		if !hasRename(pairs, want[0], want[1], false) {
			t.Fatalf("edit arg renames = %+v, want %s→%s", pairs, want[0], want[1])
		}
	}
	response := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"edit","arguments":"{\"path\":\"/a\",\"oldString\":\"x\",\"newString\":\"y\",\"replaceAll\":true}"}}]},"finish_reason":"tool_calls"}]}`)
	out := wire.RenameResponseTool(response, wire.Chat, renames)

	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	choice := payload["choices"].([]any)[0].(map[string]any)
	message := choice["message"].(map[string]any)
	call := message["tool_calls"].([]any)[0].(map[string]any)
	function := call["function"].(map[string]any)
	if function["name"] != "Edit" {
		t.Fatalf("name = %v, want Edit", function["name"])
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(function["arguments"].(string)), &args); err != nil {
		t.Fatalf("arguments: %v", err)
	}
	if args["file_path"] != "/a" || args["old_string"] != "x" || args["new_string"] != "y" || args["replace_all"] != true {
		t.Fatalf("arguments = %v, want client spellings", args)
	}
	if _, exists := args["path"]; exists {
		t.Fatalf("arguments = %v, want path removed", args)
	}
}

// A client that declares the official spelling itself must still bind, and an
// official-only key with no client slot must be dropped.
func TestArgRemapSameNameShellDropsWorkdir(t *testing.T) {
	renames := shapedChat(t, chatTool("shell", "command", "timeout"))
	if _, ok := renames.Official("shell"); !ok {
		t.Fatal("client tool shell was not bound to official shell")
	}
	if !hasRename(renames.ArgRenames("shell"), "workdir", "", true) {
		t.Fatalf("shell arg renames = %+v, want workdir dropped", renames.ArgRenames("shell"))
	}

	response := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"shell","arguments":"{\"command\":\"ls\",\"workdir\":\"/tmp\"}"}}]},"finish_reason":"tool_calls"}]}`)
	out := wire.RenameResponseTool(response, wire.Chat, renames)

	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	choice := payload["choices"].([]any)[0].(map[string]any)
	call := choice["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	var args map[string]any
	if err := json.Unmarshal([]byte(call["function"].(map[string]any)["arguments"].(string)), &args); err != nil {
		t.Fatalf("arguments: %v", err)
	}
	if args["command"] != "ls" {
		t.Fatalf("arguments = %v, want command kept", args)
	}
	if _, exists := args["workdir"]; exists {
		t.Fatalf("arguments = %v, want workdir removed", args)
	}
}

// The configuration gate clears the rewrites when disabled and keeps them
// when enabled.
func TestApplyToolArgRemapFromConfig(t *testing.T) {
	renames := shapedChat(t, chatTool("Read", "file_path"))

	off := &Gateway{cfg: config.Config{}}
	off.applyToolArgRemap(renames)
	if pairs := renames.ArgRenames("read"); len(pairs) != 0 {
		t.Fatalf("default off kept arg renames: %+v", pairs)
	}

	on := &Gateway{cfg: config.Config{}}
	on.cfg.Performance.ToolArgRemap = true
	renames = shapedChat(t, chatTool("Read", "file_path"))
	on.applyToolArgRemap(renames)
	if pairs := renames.ArgRenames("read"); len(pairs) == 0 {
		t.Fatal("enabled remap dropped the arg renames")
	}
}
