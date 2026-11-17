package gateway

import (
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
		{"shell", "Bash"},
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
