# 匿名代理活跃池 + LRU 分配 — 设计（2026-12-30）

## 意图

生产配置里 `proxyfile` 有 31760 条 decodo 静态代理（10 个端口 × 3176 条），当前匿名出口按 session hash 选起点顺序扫描，同一会话粘在同一出口，且不少条目实际返回 HTTP 407。改为在内存里维护一个容量 3000 的「已验证可用」活跃池（active pool），池内按 LRU 分配出口，定时主动验证补位，让多个会话/请求均匀分摊到不同出口。

## 方案（已选）

### 候选顺序：按端口轮转

- 候选取非 `keysOnly`、非 `#pool` 的静态代理节点，按 URL 的 `host:port` 分组（无 host 的条目如 `direct` 单独一组），组内保留配置顺序，组间轮询交错成候选序列（`10001, 10002, …, 10010, 10001, …`），避免只取到排在前面的端口。
- `#pool` 节点（resin:2260）不参与候选验证和活跃池，保持现有重试中循环使用的行为。

### 活跃池与 LRU

- 容量常量 3000（不新增配置项）。
- `anonymousNodes` 持有活跃节点列表、候选扫描游标、递增使用序号和互斥锁；`anonymousNode` 增加 `lastUsed`、`blacklisted`（407 永久拉黑，进程内）、`verifyAfter`（验证失败的重试冷却）。
- `Next()` 优先从活跃池选 `lastUsed` 最小、未被本次请求使用、且当前可用（`healthy`、未冷却、未 blocked/freeLimit、未拉黑）的节点；锁内选定并立即更新 `lastUsed`，保证并发请求不挑中同一节点。
- 活跃池没有可用节点时回退到现有全量 `nodes` 扫描逻辑（跳过黑名单），保证启动期和池耗尽时仍有出口可用。
- 放弃 session hash 粘性：`affinity` 不再影响起点。`CursorForOffset` 保留供回退路径使用；诊断 `CursorForProxy`（relay pin）保持原样不走 LRU。

### 主动验证

- 通过该代理的 Bun client 发 GET `https://opencode.ai/`，10s 超时；收到任何 HTTP 响应算可用；CONNECT 返回 407 算认证失败。
- 验证结果只写入匿名池状态，不修改共享的 `proxyTransport.healthy`（key 档保持不动）。
- 按候选游标轮转并发验证（并发度 32），跳过已在池、已拉黑、`verifyAfter` 未到期、blocked/freeLimit 的候选；扫完一圈绕回，从上次位置继续。
- 407：`blacklisted = true`，永久跳过。其他失败：记录 `verifyAfter = now + 5 分钟`，冷却期内不重复探测。

### 调用失败淘汰与补位

- 407 → 拉黑并移出活跃池。
- `MarkFailure`（传输失败/429/5xx）、`MarkFreeLimit`、abuse block（`markBlocked`）→ 移出活跃池；401/403 与确定性 4xx 请求级拒绝不移出。
- 移出只影响活跃池身份，不改变全量候选身份；冷却/`freeLimitUntil`/`blockedUntil` 到期后可经重新验证回池。
- 移出后异步通知补位，不阻塞当前请求。

### 定时维护

- `Gateway.StartAnonymousPoolMaintenance(ctx)`：启动后立即执行一轮；之后每 1 分钟 ticker 加失败移出后的通知触发；`ctx` 取消结束。由 runtime 与 `StartProxyHealthChecks` 一并启动。
- 每轮清理活跃池中已拉黑/不可用的节点；不足 3000 时按候选游标并发验证补位，直到池满、扫完一圈候选或 ctx 取消。
- 不额外周期重验池内节点；池内节点健康沿用调用失败淘汰。
- 日志沿用现有事件风格：`anonymous_pool_refill`（池大小、新增、拉黑、耗时）、`anonymous_proxy_blacklisted`（407）等。

## 约束与代价

- 放弃同会话固定出口：同一会话的 IP 会随 LRU 轮换漂移。
- 每次 `Next()` 在锁内扫描约 3000 个节点；当前 QPS 可接受，高并发下有 CPU/锁竞争成本。
- 启动补齐 3000 个需要并发探测，最坏可能数分钟；期间回退到未验证候选（与旧行为一致）。
- 可用静态出口可能不足 3000，池会停在能补到的数量。
- 永久拉黑只在进程内，重启后重新探测（再次遇到 407 会再次拉黑）。

## 测试范围

- 候选按端口轮转交错顺序。
- LRU 依次选最久未用节点；并发下不重复选中同一节点。
- 407 拉黑后不再入池/不再被选中；其他验证失败按冷却跳过。
- 调用失败移出活跃池；池内无可用时回退未验证候选中 healthy 的节点。
- 维护任务补齐到上限后停止探测；`#pool` 不参与活跃池。
- 保留现有 `pool_test.go`、`upstream_test.go`、`free_limit_rotation_test.go` 语义（与新行为冲突的 affinity 用例按新行为调整）。

验证命令：`go test ./internal/gateway ./internal/protocol`、`go build ./...`。

## 非目标

- 不改 key 档的代理分配、绑定和 RebindProxy。
- 不改 `#pool` 语义；不持久化黑名单；不新增配置项（3000、并发、周期、冷却均为常量）。
- 不改 103 服务器配置；不新增依赖。
