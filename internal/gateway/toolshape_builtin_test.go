package gateway

import (
	"encoding/json"
	"testing"

	wire "opencode2api/internal/protocol"
)

// responsesTool maps a literal entry for readability in the tables below.
func responsesTool(entry map[string]any) map[string]any {
	return entry
}

func candidatesContain(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

// The official 2.x switch tool is execute, and Codex names the patch tool
// apply_patch and the agent namespace tool spawn_agent; the candidate table has
// to cover those spellings so a declared equivalent binds.
func TestOfficialToolCandidatesCoverClientSpellings(t *testing.T) {
	cases := []struct {
		official string
		want     string
	}{
		{"execute", "Bash"},
		{"bash", "Bash"},
		{"bash", "shell"},
		{"shell", "Bash"},
		{"shell", "shell"},
		{"patch", "apply_patch"},
		{"patch", "Patch"},
		{"subagent", "spawn_agent"},
		{"subagent", "Agent"},
	}
	for _, tc := range cases {
		if !candidatesContain(OfficialToolCandidates(tc.official), tc.want) {
			t.Fatalf("OfficialToolCandidates(%q) = %v, want %q", tc.official, OfficialToolCandidates(tc.official), tc.want)
		}
	}
}

func shapedResponses(t *testing.T, tools ...map[string]any) *wire.ToolRenames {
	t.Helper()
	items := make([]any, 0, len(tools))
	for _, tool := range tools {
		items = append(items, tool)
	}
	body := map[string]any{
		"model": "x",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "hi"}},
		"tools": items,
	}
	renames, ok := renameAndCompleteTools(body, wire.Responses, false, "")
	if !ok {
		t.Fatal("shaping failed")
	}
	return renames
}

// A caller that declares the built-in Responses shell / apply_patch /
// namespace tools can execute the matching official calls, so the reply-side
// filter must not withhold them.
func TestResponsesBuiltinToolsAreDeclared(t *testing.T) {
	renames := shapedResponses(t,
		responsesTool(map[string]any{"type": "shell"}),
		responsesTool(map[string]any{"type": "apply_patch"}),
		responsesTool(map[string]any{
			"type": "namespace",
			"name": "agents",
			"tools": []any{map[string]any{
				"type": "function",
				"name": "spawn_agent",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"prompt": map[string]any{"type": "string"}},
				},
			}},
		}),
	)
	renames.SetManifest([]string{"shell", "patch", "subagent", "webfetch"})
	renames.SetFilter(wire.FilterManifestOnly)

	for _, name := range []string{"shell", "apply_patch", "spawn_agent"} {
		if renames.ShouldDrop(name) {
			t.Fatalf("%s was dropped although the caller declared it", name)
		}
	}
	if !renames.ShouldDrop("webfetch") {
		t.Fatal("an undeclared official call must still be dropped")
	}
	if client, ok := renames.Official("shell"); !ok || client != "shell" {
		t.Fatalf("official shell bound to %q (%v), want shell", client, ok)
	}
	if client, ok := renames.Official("patch"); !ok || client != "apply_patch" {
		t.Fatalf("official patch bound to %q (%v), want apply_patch", client, ok)
	}
	if !hasRename(renames.ArgRenames("shell"), "workdir", "working_directory", false) {
		t.Fatalf("shell arg renames = %+v, want workdir→working_directory", renames.ArgRenames("shell"))
	}
	if !hasRename(renames.ArgRenames("patch"), "patchText", "input", false) {
		t.Fatalf("patch arg renames = %+v, want patchText→input", renames.ArgRenames("patch"))
	}
}

// A built-in-only caller must not be treated as having no tools at all.
func TestResponsesBuiltinOnlyKeepsOfficialCall(t *testing.T) {
	renames := shapedResponses(t, responsesTool(map[string]any{"type": "shell"}))
	renames.SetManifest([]string{"shell"})
	renames.SetFilter(wire.FilterManifestOnly)

	if renames.ShouldDrop("shell") {
		t.Fatal("built-in-only caller lost the shell call")
	}
}

// The v1 key lane appends the official 1.x bash tool while OpenCode 2.x
// clients declare shell. A bash call must bind to shell instead of being
// filtered out and silently ending the turn.
func TestV1ShapedChatBindsBashToClientShell(t *testing.T) {
	body := map[string]any{
		"model":    "x",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools":    []any{chatTool("shell", "command", "timeout")},
	}
	renames, ok := renameAndCompleteTools(body, wire.Chat, true, "")
	if !ok {
		t.Fatal("shaping failed")
	}
	renames.SetFilter(wire.FilterManifestOnly)
	if client, ok := renames.Official("bash"); !ok || client != "shell" {
		t.Fatalf("official bash bound to %q (%v), want shell", client, ok)
	}
	if renames.ShouldDrop("bash") {
		t.Fatal("bash call was dropped although the caller declared shell")
	}
	response := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\",\"workdir\":\"/tmp\"}"}}]},"finish_reason":"tool_calls"}]}`)
	out := wire.RenameResponseTool(response, wire.Chat, renames)
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	choice := payload["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason = %v, want tool_calls", choice["finish_reason"])
	}
	call := choice["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	function := call["function"].(map[string]any)
	if function["name"] != "shell" {
		t.Fatalf("name = %v, want shell", function["name"])
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(function["arguments"].(string)), &args); err != nil {
		t.Fatalf("arguments: %v", err)
	}
	if args["command"] != "ls" {
		t.Fatalf("arguments = %v, want command kept", args)
	}
	if _, exists := args["workdir"]; exists {
		t.Fatalf("arguments = %v, want workdir removed", args)
	}
}
