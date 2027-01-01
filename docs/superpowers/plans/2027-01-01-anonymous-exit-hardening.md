# 匿名出口稳定性加固 — 实施计划

> 对应设计：`docs/superpowers/specs/2027-01-01-anonymous-exit-hardening-design.md`
> 分支：`optimize/anonymous-exit-hardening`
> 执行方式：按 P0 → P1 → P2 顺序，小步提交；每阶段先写失败测试再改实现。

## 全局约定

- 只改与匿名出口相关的代码和文档；不改 key 档、WARP 路由、生产配置。
- 测试不访问网络：沿用 `stubRoundTripper`、`sharedSequence`、`newTestAnonymousPool` 等测试替身。
- 每个阶段完成后运行最小验证：`go test ./internal/gateway ./internal/config`；最后运行 `go build ./...`。
- 提交信息沿用仓库风格（`fix(gateway): ...`、`feat(gateway): ...`）。

## 阶段 P0：失败预算与空代理保护

### Task P0-1 收紧默认失败预算

**文件**

- `internal/gateway/upstream.go`
- `internal/config/config.go`（注释）
- `internal/gateway/upstream_test.go`

**改动**

1. `defaultMaxAnonymousExits` 从 `8` 改为 `3`。
2. 更新 `PerformanceConfig.MaxAnonymousExits` 注释中的默认值说明；不再声称还会尝试 v1 路线（代码只走 v2，注释按现有行为修正即可）。
3. 确认 `README.md` / `config.example.json` 中若有 `max_anonymous_exits` 默认 8 的说明，按实际配置语义同步为 3。

**测试（先失败）**

- 在 `upstream_test.go` 新增/调整：未配置 `MaxAnonymousExits` 时，一个全部 429 的匿名请求最多尝试 3 个静态出口。
- 显式配置 `MaxAnonymousExits: 5` 时仍允许走 5 个出口（验证配置覆盖默认值）。

**验证**

```bash
go test ./internal/gateway -run 'Test.*Anonymous.*(Budget|Exits|Limit)' -count=1
```

### Task P0-2 free-limit 轮换上限

**文件**

- `internal/gateway/upstream.go`
- `internal/gateway/free_limit_rotation_test.go`
- `internal/gateway/upstream_test.go`

**改动**

1. 新增常量 `maxAnonymousFreeLimitRotations = 3`。
2. `doAnonymousProxyUpstream` 增加请求内计数 `freeLimitRotations`。仅在 `peekFreeUsageLimit(resp)` 且 `FreeLimitRotation` 为 true 时递增。
3. 未达上限：保持现有行为——`MarkFreeLimit(node, resp)`、`NoteNeutral()`、`rotatedFreeLimit = true` 继续下一个出口。
4. 达到上限：仍调用 `MarkFreeLimit` 冷却当前出口并记录日志，但不再继续；保留该 429（含 `Retry-After`）为 `lastResponse`，最终返回 `errFreeUsageLimit`。
5. 顺手删除 `doAnonymousProxyUpstream` 末尾重复的 `if blocked` 分支（保留返回 `errFreeTierIPBlocked` 的那一个），不改其他 blocked 语义。

**测试（先失败）**

- `free_limit_rotation_test.go`：构造 5 个出口全部返回 `FreeUsageLimitError`，开启 `free_limit_rotation` 且 `MaxAnonymousExits: 8`。断言：
  - HTTP 调用次数为 3；
  - 返回 429，且最终响应的 `Retry-After` 来自最后一次尝试；
  - 三个被尝试出口已冷却，其余未被尝试。
- 现有“第一个 429、第二个 200”的用例保持通过。
- `upstream_test.go`：`FreeLimitRotation=false` 时仍然第一次 429 就停止，不受新上限影响。

**验证**

```bash
go test ./internal/gateway -run 'Test.*FreeLimit|Test.*Anonymous' -count=1
```

### Task P0-3 空 proxyfile 不回退 direct

**文件**

- `internal/config/proxy.go`
- 新增 `internal/config/proxy_test.go`
- `cmd/opencode2api/reload_test.go`（如现有行为受影响则更新）

**改动**

1. `resolveProxyFiles` 中，读取 `proxyfile` 后若 `len(cfg.Proxies) == 0 && len(proxies) == 0`，返回明确错误，例如：
   `fmt.Errorf("proxy file %s contains no proxies", resolved)`
2. 不改变以下行为：未配置 `proxyfile` 且无 `proxies` 时仍默认 `direct`；显式 `proxies` 非空时允许 `proxyfile` 为空并继续使用显式列表。
3. 错误由 `config.Normalize` 返回：启动时阻止启动；热重载时 `applyLocked` 在 `Normalize` 失败后保留旧 runtime。

**测试（先失败）**

- `proxy_test.go`：
  - `ProxyFile` 指向只含空行/注释的文件，`Proxies` 为空 → `Normalize` 返回错误，错误不包含文件内容/凭据。
  - 同一文件 + `Proxies: []string{"direct"}` → 成功，runtime 代理为 `direct`。
  - 未设置 `ProxyFile`、`Proxies` 为空 → 成功且 runtime 代理为 `direct`。
  - `proxyfile` 不存在 → 仍返回读取错误。
- 若 `reload_test.go` 有“空 proxyfile 回退 direct”的断言，改为断言 reload 失败且旧配置继续生效。

**验证**

```bash
go test ./internal/config ./internal/gateway ./cmd/opencode2api -run 'Test.*Proxy|Test.*Reload' -count=1
```

**P0 提交点**：可拆为 2–3 个提交，或合并为一个 `fix(gateway): harden anonymous exit failover budget and empty proxyfile`。

## 阶段 P1：持久化出口冷却

### Task P1-1 状态存储与出口标识

**新增文件**

- `internal/gateway/exit_state.go`
- `internal/gateway/exit_state_test.go`

**状态结构**

```go
type exitStateEntry struct {
    BlockedUntil   time.Time `json:"blocked_until,omitempty"`
    FreeLimitUntil time.Time `json:"free_limit_until,omitempty"`
}

type exitStateFile struct {
    Version int                       `json:"version"`
    Exits   map[string]exitStateEntry `json:"exits"`
}

type exitStateStore struct {
    path   string
    logger *slog.Logger
    mu     sync.Mutex
    exits  map[string]exitStateEntry
}
```

常量：状态版本 `1`、最大条目 `4096`。

**函数**

- `newExitStateStore(path string, logger *slog.Logger) *exitStateStore`
  - `path == ""`：纯内存，不读写磁盘。
  - 文件不存在：空状态。
  - 读取/解析失败：warn 日志（不打印文件内容），空状态继续。
  - 加载后清理 `BlockedUntil`、`FreeLimitUntil` 都已过期的条目。
- `exitStateKey(proxy *proxyTransport) string`
  - `direct`/`direct4`/`direct6` 直接使用字面名。
  - 其他出口解析 `proxy.name`（经 `config.ParseProxyEntry` 去 `#pool`），构造不含密码的规范 URL：scheme、username（如有）、host、路径；密码替换为空。对规范字符串做 SHA-256 十六进制。
  - 失败时退回对脱敏后的 `proxy.name` 做哈希，保证仍不落明文凭据。
- `store.record(key string, blockedUntil, freeLimitUntil time.Time)`
  - 与现有条目取较晚时间，清理过期项，超过 4096 时按最早到期优先淘汰，然后原子写盘。
  - 写盘失败只 warn。
- 原子写：同目录 `os.CreateTemp`，写 JSON、`Sync`、权限 `0600`、关闭、`os.Rename`；失败清理临时文件。文件内容不包含代理 URL 或凭据，仅键哈希和时间。

**测试**

- free-limit / blocked 记录后文件存在，JSON 可解码，键为 64 位十六进制且不等于原始代理字符串；文件字节不包含用户名、密码、host:port。
- 相同代理密码变化时 `exitStateKey` 相同；不同 host 或用户名不同则 key 不同。
- 过期条目在加载/记录时被清理；超过 4096 条时淘汰最早到期项。
- 损坏 JSON 不 panic、不阻止构造，store 为空。
- `path == ""` 不创建文件。

### Task P1-2 把持久化接入 transport 标记路径

**文件**

- `internal/gateway/pool.go`
- `internal/gateway/exit_state.go`（如需要辅助方法）
- `internal/gateway/exit_state_test.go`

**改动**

1. `proxyTransport` 增加仅运行时的字段：`exitState *exitStateStore`、`exitStateKey string`（或在绑定后计算并保存）。
2. `markFreeLimit(until)` 与 `markBlocked(until)` 在更新原子字段后，如果 `exitState != nil`，调用 `store.record` 更新对应时间。保持两条方法现有 nil 安全和覆盖语义。
3. 不持久化 `anonymousNode.cooldownUntil`（普通传输失败冷却）与 `failures`。
4. `refresh.go` 的 `restoreProxy` 仍需清理传输恢复后的匿名冷却（包括 `blockedUntil`/`freeLimitUntil`）与状态文件同步：如果恢复会清除某出口的持久化 blocked/free-limit 记录，需新增 store 清除方法并删除对应字段/条目。若设计上选择不让普通健康检查清除 abuse/free-limit 冷却，则明确保持不清除并在测试中固定该行为；实现时优先保持现有 `restoreProxy` 语义（恢复会清冷却），同时同步删除状态文件中的对应到期时间，避免重启后复活。

**注意**：实现前先读 `refresh.go` 确认 `restoreProxy` 当前清理哪些字段，按其现有语义对齐；不要扩大修改范围。

**测试**

- `markFreeLimit` / `markBlocked` 后新构造的 store 能读回相同到期时间。
- 热路径的 `proxy.freeLimitBlocked(now)` / `blocked(now)` 行为不变。
- 绑定 store 后恢复流程会删除对应持久化记录（若按上述语义实现）。

### Task P1-3 在 RuntimeController 中共享状态并跨重载恢复

**文件**

- `internal/gateway/runtime.go`
- `internal/gateway/gateway.go`
- `internal/gateway/exit_state_test.go` 或新增 `internal/gateway/runtime_exit_state_test.go`

**改动**

1. `RuntimeManager`：在 `rotation.New` 附近创建 `manager.exitStates = newExitStateStore(configPath+".exits.json", logger)`（`configPath == ""` 自动纯内存）。
2. `RuntimeController` 增加 `exitStates *exitStateStore` 字段。
3. `manager.build` 成功 `New` 后调用 `gateway.attachExitState(manager.exitStates)`：
   - 遍历 `gateway.transports.items`，设置每个 transport 的 store 与 key；
   - 将 store 中未到期的 `BlockedUntil`/`FreeLimitUntil` 写入 transport 原子字段（取现有值与持久值的较晚者）。
4. `Gateway.New` 签名不变；未绑定 store 的测试直接构造 Gateway 时仍保持纯内存。
5. 检查 `config.go` 的 protected 文件列表（`validateLogFilePath`）：把 `base + ".exits.json"` 加入保护，避免日志路径覆盖状态文件。
6. `.gitignore` 加入 `*.exits.json`（若 json 状态文件已有通配则按现状处理）。
7. README 状态文件表补充 `<config>.exits.json`（持久化的匿名出口 free-limit / abuse 冷却；不含凭据）。若多语言 README 都维护同一张表，只更新与本次范围一致的条目，避免大面积翻译改动。

**测试**

- 在临时目录创建 `config.json` 和 store，标记出口 free-limit 后关闭；用同一路径重新创建 store 并 `attachExitState` 到新 Gateway，断言新 transport 的 `freeLimitBlocked` 生效。
- 热重载路径：同一 manager 的 `exitStates` 被新旧 runtime 共享；新配置构建后旧冷却仍生效。
- 过期记录不会让新 transport 冷却。
- `validateLogFilePath` 拒绝把日志写到 `.exits.json`。

**验证**

```bash
go test ./internal/gateway ./internal/config -run 'Test.*ExitState|Test.*Proxy|Test.*FreeLimit' -count=1
```

**P1 提交点**：`feat(gateway): persist anonymous exit cooldowns across reloads`。

## 阶段 P2：额度感知活跃池 v2（默认关闭）

### Task P2-1 配置开关

**文件**

- `internal/config/config.go`
- `config.example.json`
- `README.md` 及多语言状态/配置说明中对应 `performance` 表（按仓库现有结构最小更新）

**改动**

1. `PerformanceConfig` 增加：
   ```go
   AnonymousActivePool bool `json:"anonymous_active_pool"`
   ```
   注释说明默认 false；开启后后台会向当前免费模型发送真实小请求验证出口，会消耗免费额度。
2. `config.example.json` 的 `performance` 下增加 `"anonymous_active_pool": false`。
3. 文档配置表补充该字段。默认关闭保证现有行为不变。

**测试**

- 配置 JSON 解析 `anonymous_active_pool: true/false` 正确；`Normalize` 不改变默认值（未设置即 false）。

### Task P2-2 活跃池数据结构与 least-in-flight 选择

**文件**

- `internal/gateway/pool.go`
- 新增 `internal/gateway/pool_active.go`
- 新增 `internal/gateway/pool_active_test.go`

**数据结构（加入 `anonymousNodes` 或独立字段）**

- `anonymousNodes` 增加受 mutex 保护的活跃池成员表（容量 16）与唤醒 channel。
- `anonymousNode` 增加：
  - `inflight atomic.Int64`
  - `lastUsed atomic.Int64`（UnixNano）
  - `verifyAfter atomic.Int64`（失败后 5 分钟内不重试）
- `proxyTransport` 增加 `authFailed atomic.Bool`（407 进程内永久跳过，仅匿名活跃池使用）。

**函数**

- 容量与常量：
  - `anonymousActivePoolSize = 16`
  - `anonymousActiveProbeConcurrency = 4`
  - `anonymousActiveProbeTimeout = 20 * time.Second`
  - `anonymousActiveRetryCooldown = 5 * time.Minute`
  - `anonymousActivePoolMaintenanceInterval = time.Minute`
- 候选收集：
  - 只收 `!proxy.keysOnly && !proxy.pool && !proxy.authFailed` 且 `proxy.healthy.Load()` 的节点；`direct` 节点纳入。
  - 按 `host:port` 分组轮转交错（复用 `ParseProxyEntry` + `url.Parse` 逻辑，参考已回滚的 `32e3dd6:internal/gateway/pool_active.go` 的 `interleaveCandidateNodes`）。
- 添加/移除：
  - `(p *anonymousNodes) addActive(node *anonymousNode) bool`：去重、容量已满不加入。
  - `(p *anonymousNodes) removeActive(node *anonymousNode)`：移出并通知补池。
  - `(p *anonymousNodes) activeAvailable(now time.Time) []*anonymousNode`：过滤 `proxy.healthy.Load()`、`!proxy.blocked(now)`、`!proxy.freeLimitBlocked(now)`、`!proxy.authFailed.Load()`、`node.cooldownUntil.Load() <= now.UnixNano()`。
- 选择：
  - `(p *anonymousNodes) acquireActive(now time.Time, exclude map[*anonymousNode]bool) (*anonymousNode, func())`：
    - 在可用活跃节点中排除 `exclude`；
    - 选 `inflight` 最少者，并列选 `lastUsed` 最小者，再按 `node.proxy.index` 稳定排序；
    - 选中后 `inflight.Add(1)`、`lastUsed.Store(now.UnixNano())`，返回释放函数，释放函数必须只减一次（用 `sync.Once` 或布尔保护）。
  - 活跃池只是选择偏好：`doAnonymousProxyUpstream` 每次选节点时先尝试 `acquireActive`，成功则记录 `exclude[node]=true` 并在本轮尝试结束前释放；没有可用节点时回退现有 `cursor.Next()`，且跳过已尝试节点。尝试次数仍计入同一 `limit`，free-limit 仍受 `maxAnonymousFreeLimitRotations` 限制。
- 仅在 `g.cfg.Performance.AnonymousActivePool` 为 true 且非 relay-pinned、非 title 请求时启用活跃池优先选择；关闭时完全走现有 cursor。

**测试（先失败）**

- 选择顺序：两个可用节点，A 已有 1 个 inflight、B 为 0 → 选 B；都为 0 时 `lastUsed` 更早者优先；并列按 proxy index。
- 获取后 inflight+1、lastUsed 更新；调用释放函数后恢复；重复释放不变成负数。
- 活跃节点被 `markFreeLimit`、`markBlocked`、`MarkFailure` 或 `healthy=false` 后不再被选中。
- `AnonymousActivePool=false` 时 `acquireActive` 不被使用（或返回 nil），行为与当前测试一致。
- 回退路径：活跃池为空时仍能从 `CursorForOffset` 取节点，且总数受 P0 的 `limit` 和 free-limit 上限约束。
- 请求因成功/429/错误/ctx 取消各路径退出后 inflight 都归零。

### Task P2-3 单出口真实探测

**文件**

- `internal/gateway/probe.go`（如果抽公共辅助）
- `internal/gateway/pool_active.go`
- 新增 `internal/gateway/pool_active_probe_test.go`

**改动**

1. 新增 `probeAnonymousExit(ctx context.Context, node *anonymousNode, model string) exitProbeOutcome`：
   - 使用 `probePayload(model, protocol, effort, models.IsV1Upstream(baseURL), g.requestEnvironment(ctx))` 生成最小请求；`protocol` 与 `effort` 与 `probeFreeModel` 当前对免费模型的选择保持一致（可复用其中构造逻辑，必要时抽出 helper，避免复制）。
   - 请求经 `upstreamRequest(ctx, baseURL, protocol, payload, probeRequestIDs(), anonymousZenKey)`，用 `g.inferenceClient(node.proxy, baseURL, model)` + `doInferenceAttempt` 发出；探测超时 20 秒（独立 context）。
   - 不调用 `observeAnonymousResult`、`probeFreeModel` 的 `NoteSuccess()` 或改变匿名 circuit breaker 状态。
   - 2xx 且响应体可完整读完（限制读取上限，如 1 MiB，检查读取错误）：`exitProbeOK`。
   - `FreeUsageLimitError`：`exitProbeFreeLimit`，调用 `node.proxy.markFreeLimit` 时间按响应 `Retry-After` 计算（无则现有 15 分钟默认规则）。
   - abuse IP block：`exitProbeBlocked`，调用 `node.proxy.markBlocked(time.Now().Add(g.freeTierBlockTTL()))`。
   - HTTP 407：`exitProbeAuthFailed`，`node.proxy.authFailed.Store(true)`。
   - `model_unavailable`（按现有错误识别逻辑）：`exitProbeModelUnavailable`，不惩罚出口。
   - 其他传输/HTTP 失败：`exitProbeRetryLater`，设置 `node.verifyAfter = now+5m`。
2. 模型选择：`selectActiveProbeModel()` 从 `g.catalog.List()` 选免费模型，优先未被 availability 标记为 Disabled 的模型；没有免费模型则跳过本轮。
3. 探测并发 4，使用 `errgroup` 或 `sync.WaitGroup` + 信号量；每个候选一个并发槽。遇到 `exitProbeModelUnavailable` 时取消本轮剩余探测。

**测试**

- 用 stub transport 驱动 `probeAnonymousExit`（或更小的内部 helper）：
  - 200 完整 SSE → OK；
  - 429 `FreeUsageLimitError` → free-limit 且冷却；
  - abuse 403 → blocked 且冷却；
  - 407 → authFailed；
  - `model_unavailable` → 不设置 verifyAfter、不冷却；
  - 500/传输错误 → 不冷却、verifyAfter 约 5 分钟后；
  - 确认探测前后匿名 breaker 状态未改变。

### Task P2-4 后台补池与失败触发

**文件**

- `internal/gateway/pool_active.go`
- `internal/gateway/runtime.go`
- `internal/gateway/upstream.go`
- `internal/gateway/pool_active_test.go`

**改动**

1. `(g *Gateway) StartAnonymousPoolMaintenance(ctx context.Context)`：
   - 仅当 `cfg.Performance.AnonymousActivePool` 为 true 且 `g.anonymous != nil` 时启动 goroutine；否则直接返回。
   - 启动后立即执行一轮补池，之后每 1 分钟执行；同时监听“需要补池”的唤醒 channel。
   - ctx 取消时退出。
2. `(g *Gateway) refillAnonymousActivePool(ctx context.Context)`：
   - 若活跃池已有 >= 16 个可用节点直接返回；
   - 收集候选并跳过已有、`authFailed`、冷却中（blocked/freeLimit/cooldownUntil）以及 `verifyAfter` 未到期的候选；
   - 并发执行 `probeAnonymousExit`；成功则 `addActive`；达到容量后停止提交新探测（已提交的结果仍处理，addActive 容量保护）。
   - 出口因 free-limit/abuse 冷却时自然不入池；不再对池内节点做周期重验。
3. 在 `RuntimeController.start` 中调用 `runtime.gateway.StartAnonymousPoolMaintenance(runtimeCtx)`，与 health checks 并列；旧 runtime cancel 后 goroutine 退出。
4. 失败触发补池：
   - `doAnonymousProxyUpstream` 中：活跃节点被 `MarkFreeLimit`、`markBlocked`、`MarkFailure`、或 407 移出/不可用时，调用非阻塞 `requestActivePoolRefill()`。
   - 成功路径无需补池。
5. 407 拉黑只在进程内：重启后新 Gateway 的 `authFailed` 从零开始，重新探测。
6. 保持旧逻辑：`free_limit_rotation` 关闭时第一次额度耗尽即结束请求；开启时按 P0 上限轮换。

**测试**

- 补池：用假的探测函数（通过包内可替换钩子或注入 `probeAnonymousExitFn` 字段，仅测试使用）验证：
  - 只对符合条件的候选调用探测；
  - 成功节点加入，失败节点按 `verifyAfter` 跳过、冷却节点跳过、authFailed 跳过；
  - 容量 16 满后不再提交新探测；
  - 一次 `model_unavailable` 停止本轮剩余探测；
  - 异步唤醒在节点被移除后触发补池（用短间隔测试或直接调用 refill + 断言 channel）。
- 活跃池优先选择集成测试：两个静态出口，活跃池只含第二个且其更快成功，断言请求优先走第二个；活跃池为空时走原 cursor。
- 共享预算集成测试：活跃池 10 个可用节点，全部 429，断言一次请求最多尝试 3 个（受 P0 限制），不是 10 或 16。
- 默认关闭测试：`AnonymousActivePool=false` 时启动维护不发出任何探测请求。
- 热重载测试：旧 runtime 的维护 goroutine 在 Apply 后被取消，新 runtime 若不支持或关闭开关则不再探测。

**验证**

```bash
go test ./internal/gateway ./internal/config -count=1
go build ./...
```

**P2 提交点**：可拆为 `feat(gateway): add opt-in active anonymous exit pool` 与测试/文档提交。

## 文档更新

1. `docs/superpowers/specs/2027-01-01-anonymous-exit-hardening-design.md`：若实现期间有与设计不同的必要取舍，在合并前同步更新。
2. `README.md` 及对应配置文档/多语言 README：
   - `performance.max_anonymous_exits` 默认值 3；
   - `proxyfile` 为空且无显式 `proxies` 时启动/重载失败；
   - `performance.anonymous_active_pool` 默认 false 及额度消耗提示；
   - 状态文件表增加 `config.json.exits.json`，说明只存哈希 ID 与到期时间。
3. `config.example.json`：添加 `anonymous_active_pool: false`（如有 `max_anonymous_exits` 示例数值也保持与默认一致，但无需主动添加未存在字段）。

## 最终验证

按用户要求只做最小验证，不扩大范围：

```bash
go test ./internal/gateway ./internal/config ./internal/models -count=1
go build ./...
```

如某阶段测试失败，先修复对应阶段再进入下一阶段；不要跳过 P0/P1 的失败测试直接做 P2。不执行生产部署、不访问 103 主机、不改 `compose.yaml`。
