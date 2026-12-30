# 修复长会话自动停止与 Free usage limit 实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 修复 opencode2api 两个线上问题：长会话中 assistant 静默结束（工具调用被过滤掉）和同一会话固定命中已耗尽免费额度的 Zen key 后返回 429。

**Architecture:** 两处均为局部修正。问题 1 在 gateway 的工具别名绑定表补齐 v1 官方工具 `bash` 到 OpenCode 2.x 客户端 `shell` 的映射，使 `tool_call_filter=manifest-only` 不再把它当成不可执行调用丢弃。问题 2 在 key 档的 free-limit 处理里把 429 `FreeUsageLimitError` 视为单 key 额度耗尽：该 key 已被 `observeKeyResult`→`MarkFailure` 按 Retry-After 冷却，循环继续尝试下一把未冷却 key；所有 key 都冷却后立即返回最后一个 429。

**Tech Stack:** Go 1.x、`internal/gateway`、`internal/protocol`、标准库 `testing`。

**Spec:** 本次会话根因调研结论（无独立 spec 文件；关键事实见下方 Global Constraints）。

## Global Constraints

- 现有 `performance.tool_call_filter` 配置语义不变：`manifest-only` 仍丢弃客户端无法执行的官方工具调用；只修正“声明了等价客户端工具却被误判为不可执行”的绑定。
- 不修改 103 服务器配置，不改 `config.json`。
- key 档遇到 `FreeUsageLimitError` 时必须保留上游 429 响应和 `Retry-After` 给客户端，且不得重试同一把已冷却 key 直到 `retry.max_attempts` 空转。
- 诊断请求（`WithDiagnosticRequest`）不得产生 key 冷却副作用；保持现有 `isDiagnosticRequest` 保护。
- 不新增依赖、不写新配置文件、不扩大改动范围到匿名出口轮换逻辑。
- 现有测试命令执行范围：`go test ./internal/gateway ./internal/protocol`；构建检查 `go build ./...`。

## Approaches

- **问题 1：** 选 A —— 在 `OfficialToolCandidates` 里为 `bash/shell/execute` 增加 `shell` 候选，让客户端声明的 `shell` 与 v1 官方 `bash` 绑定，调用原样恢复成 `shell` 并做参数键重映射。B（关闭 `tool_call_filter`）会把客户端不认识的官方工具名直接发给客户端，不解决执行问题；C（删掉官方工具集追加）破坏免费档 agent-shaped 请求约束。
- **问题 2：** 选 A —— key 档 free-limit 改为逐 key 轮换（冷却当前 key，继续下一把；全部冷却立即结束）。B（保持 fail-fast 或仅靠 `identity.enabled`）不解决同一会话固定起始 key 的 429；日志已证明额度是 key 级的（`RCb2T` 429 后新会话换 key 成功）。

## Review Focus

- 客户端声明小写 `shell` 时 `bash` 必须绑定成功且不被 `ShouldDrop` 丢弃；声明 `Bash` 的旧客户端行为不能回归。
- 绑定后 `bash` 的参数键按声明 schema 重映射（`workdir` 保留或丢弃由客户端 schema 决定）。
- 同一会话多个 key 时，第一把 429、第二把 200 必须成功返回 200，attempts == 2。
- 所有 key 都 429 时只尝试每把 key 一次，返回最后 429 与 `Retry-After`，不循环到 `max_attempts` 空转。
- 非诊断 ctx 下 free-limit 的 key 必须进入冷却；诊断 ctx 下不改变 key 冷却状态。

---

### Task 1: 绑定 v1 官方 `bash` 到客户端 `shell`

**Files:**

- Modify: `internal/gateway/toolshape.go:89-121` (`OfficialToolCandidates`)
- Test: `internal/gateway/toolshape_builtin_test.go`

**Interfaces:**

- Consumes: `renameAndCompleteTools(payload, wire.Chat, true, "")`、`wire.RenameResponseTool(response, wire.Chat, renames)`、已有测试辅助 `chatTool(name, props...)`
- Produces: `OfficialToolCandidates("bash"|"shell"|"execute")` 返回包含 `"shell"` 的候选列表

- [ ] **Step 1: 写失败测试**

在 `internal/gateway/toolshape_builtin_test.go`：

1. 在 `TestOfficialToolCandidatesCoverClientSpellings` 的 cases 增加 `{"bash", "shell"}` 与 `{"shell", "shell"}`。
2. 新增 v1 全链路回归测试：

```go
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
```

注：测试文件已有 `testing` 引用，需补 `encoding/json` import。

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/gateway -run 'TestOfficialToolCandidatesCoverClientSpellings|TestV1ShapedChatBindsBashToClientShell' -v`

Expected: FAIL，`OfficialToolCandidates("bash")` 缺少 `shell` / `official bash bound to "" (false), want shell`。

- [ ] **Step 3: 实现候选别名**

`internal/gateway/toolshape.go` 的 `OfficialToolCandidates`：

```go
case "bash", "shell", "execute":
	return []string{"Bash", "shell"}
```

保持 `"Bash"` 在前，旧客户端（Claude Code 风格）绑定不变。

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/gateway -run 'TestOfficialToolCandidatesCoverClientSpellings|TestV1ShapedChatBindsBashToClientShell|TestArgRemapSameNameShellDropsWorkdir' -v`

Expected: PASS。

- [ ] **Step 5: Commit**

```bash
git add internal/gateway/toolshape.go internal/gateway/toolshape_builtin_test.go
git commit -m "fix: bind v1 bash tool to client shell tool"
```

---

### Task 2: key 档 FreeUsageLimit 逐 key 轮换并提前止损

**Files:**

- Modify: `internal/gateway/pool.go:1034-1056` 附近（新增 `HasReadyKey`）
- Modify: `internal/gateway/upstream.go:403-410`（外层日志/注释）
- Modify: `internal/gateway/upstream.go:1308-1317`（key 档 free-limit 分支）
- Test: `internal/gateway/upstream_test.go`

**Interfaces:**

- Consumes: `(*upstreamNodes).MarkFailure`（通过 `observeKeyResult` 已完成 429 key 冷却）、`nodes.CursorFor(ids.Session)` 的 `nodeCursor.Next()`
- Produces: `func (p *upstreamNodes) HasReadyKey() bool`（存在 `cooldownUntil <= now` 的 key 时返回 true）

- [ ] **Step 1: 更新旧测试并写失败测试**

在 `internal/gateway/upstream_test.go`：

1. 将 `TestRouteStopsOnFreeUsageLimitAcrossKeyTiers` 重命名/改断言为 `TestRouteRotatesThroughKeysOnFreeUsageLimit`：仍用 diagnostic ctx，3 把 zen key 全返回 429，断言 `attempts == 3`（每把尝试一次）且返回 429。
2. 新增第一把 429、第二把 200 的成功测试（复用 `sharedSequence`/`responseStep`）：

```go
func TestKeyTierRotatesToNextKeyOnFreeUsageLimit(t *testing.T) {
	header := make(http.Header)
	header.Set("Retry-After", "3600")
	seq := &sharedSequence{steps: []responseStep{
		{http.StatusTooManyRequests, freeLimitBody, header},
		{http.StatusOK, `{"ok":true}`, nil},
	}}
	g := newSequenceTierGateway(t, seq, []string{"zen-key-1", "zen-key-2"})
	ctx := WithDiagnosticRequest(context.Background())
	route := models.Route{ID: "test-free", Tier: config.TierZen, Protocol: wire.Chat, Anonymous: false}
	resp, err, attempts := g.doKeyUpstream(ctx, route, routeBodies(), testRequestIDs(), 0)
	if err != nil {
		t.Fatalf("doKeyUpstream error = %v", err)
	}
	if resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("resp = %v, want 200 from second key", resp)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}
```

其中 `newSequenceTierGateway`（测试文件内新增辅助函数）按 `newTierGatewayWithBody` 的构造方式，把 proxy 的 `client`/`bun` 换成 `&http.Client{Transport: seq}`，`Retry.MaxAttempts = len(keys)`，设置 `cfg.Upstream.Zen = "http://zen.test"`。

3. 新增“所有 key 耗尽时限流并冷却、不空转”测试（非诊断 ctx，使 `observeKeyResult` 生效）：

```go
func TestKeyTierCoolsAllKeysAndStopsOnFreeUsageLimit(t *testing.T) {
	g, err := newTierGatewayWithBody(http.StatusTooManyRequests, freeLimitBody, []string{"zen-key-1", "zen-key-2"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	route := models.Route{ID: "test-free", Tier: config.TierZen, Protocol: wire.Chat, Anonymous: false}
	resp, _, attempts, err := g.doUpstreamTiers(context.Background(), route, routeBodies(), testRequestIDs(), 0)
	if err != nil {
		t.Fatalf("doUpstreamTiers error = %v", err)
	}
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("resp = %v, want 429", resp)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (one per key, no retry loop)", attempts)
	}
	now := time.Now().UnixNano()
	for i, node := range g.zenNodes.nodes {
		if node.cooldownUntil.Load() <= now {
			t.Fatalf("key %d was not cooled after free usage limit", i)
		}
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/gateway -run 'TestRouteRotatesThroughKeysOnFreeUsageLimit|TestKeyTierRotatesToNextKeyOnFreeUsageLimit|TestKeyTierCoolsAllKeysAndStopsOnFreeUsageLimit' -v`

Expected: FAIL，`attempts == 1`（当前 free-limit 后立即 return）/ 第二把 key 未被尝试。

- [ ] **Step 3: 实现 `HasReadyKey`**

`internal/gateway/pool.go` 在 `MarkSuccess`/`MarkFailure` 附近新增：

```go
// HasReadyKey reports whether any key is outside its cooldown window.
func (p *upstreamNodes) HasReadyKey() bool {
	if p == nil {
		return false
	}
	now := time.Now().UnixNano()
	for _, node := range p.nodes {
		if node.cooldownUntil.Load() <= now {
			return true
		}
	}
	return false
}
```

- [ ] **Step 4: 改写 key 档 free-limit 分支**

`internal/gateway/upstream.go:1308-1317`：

```go
// The free tier allowance is per key: an exhausted key is cooled for its
// Retry-After by observeKeyResult above, so keep walking the remaining keys
// and only hand the last 429 back once every key is cooling.
if peekFreeUsageLimit(resp) {
	g.monitor.RecordFreeLimit()
	if !nodes.HasReadyKey() {
		g.logger.Warn("free tier allowance exhausted on all keys", "component", "upstream", "event", "free_usage_limit", "request_id", ids.Request, "attempt", attempts, "tier", route.Tier, "key_id", keyID, "status", resp.StatusCode, "retry_after", resp.Header.Get("Retry-After"))
		return resp, nil, attempts
	}
	g.logger.Warn("free tier allowance exhausted on this key; rotating", "component", "upstream", "event", "free_usage_limit_rotate", "request_id", ids.Request, "attempt", attempts, "tier", route.Tier, "key_id", keyID, "status", resp.StatusCode, "retry_after", resp.Header.Get("Retry-After"))
	continue
}
```

同时把 `internal/gateway/upstream.go:403-410` 外层分支的注释/事件文案改为“之前 key 档已耗尽所有 key，不再尝试其他 key tier”，行为保持直接返回 429（不改变跨 tier 语义）。

- [ ] **Step 5: 运行测试确认通过**

Run: `go test ./internal/gateway -run 'FreeUsageLimit|FreeLimit' -v`

Expected: PASS（含原有匿名出口轮换测试）。

- [ ] **Step 6: Commit**

```bash
git add internal/gateway/pool.go internal/gateway/upstream.go internal/gateway/upstream_test.go
git commit -m "fix: rotate zen keys on free usage limit"
```

---

### Task 3: 收尾全量检查

**Files:** 无新增/修改文件（仅验证）

- [ ] **Step 1: 运行受影响包测试**

Run: `go test ./internal/gateway ./internal/protocol`

Expected: PASS。

- [ ] **Step 2: 编译检查**

Run: `go build ./...`

Expected: 退出码 0。

- [ ] **Step 3: 汇报改动**

说明两个 commit、验证命令结果；如用户要求部署再执行 103 镜像重建/重启，不在本计划内自动执行。
