# 匿名出口稳定性加固 — 设计（2027-01-01）

## 意图

上一版「匿名代理活跃池 + LRU」在生产回滚，直接原因有两点：

- 活跃池只用 `GET https://opencode.ai/` 判断可达，把「主站可达但免费额度已耗尽」的出口留在池中；
- 单请求默认最多走 8 个静态出口，且可配置更大，再乘上两条上游路径，最坏情况下一次请求放大成大量 429 重试，延迟回归 5–6 倍。

本次目标不是恢复旧活跃池，而是按风险分阶段修复匿名出口层的可靠性：先收紧单请求失败预算并保护空代理列表，再让出口冷却跨重启/热重载保留，最后以配置开关引入额度感知的活跃池 v2。

## 目标

- 单请求匿名失败切换有明确上限；重复 free-limit 429 不会把一次请求拖成长时间重试。
- `proxyfile` 配置存在但解析为空时，不静默回退到 `direct`。
- 静态代理和 direct 的 free-limit / abuse 冷却跨进程重启和配置热重载保留。
- 可选的活跃池 v2 只接纳真实小请求验证成功的出口，按「在途请求最少、其次最久未用」分配，失败退出后异步补池。
- 默认行为保持安全：活跃池 v2 默认关闭，可通过配置开启验证。

## 非目标

- 不改 key 档的代理绑定、RebindProxy、Zen/Go key 分配。
- 不改 `#pool` 轮换代理语义；活跃池只处理静态出口。
- 不把每日重置时间兜底直接加入本次实现。上游重置时间尚未实测确认，继续保留无 `Retry-After` 时 15 分钟冷却，等确认后再改。
- 不引入每出口独立 `ses_` 会话 ID；本地在线请求的 v2 会话头与指纹相关，需单独验证。
- 不部署到 103，不修改生产配置，不新增外部依赖。

## 约束

- 继续使用现有 `probePayload`、`probeFreeModel`、Bun client、`MarkFreeLimit`、`markBlocked`、`Retry-After` 解析。
- 状态文件不保存代理 URL、用户名或密码，只保存不可逆的出口标识哈希和到期时间。
- 后台探测会消耗免费额度，因此活跃池 v2 必须显式开启，且默认关闭。
- 保持 `RuntimeController` 热重载模型：配置变更构建新 Gateway，后台循环随 runtime 启动/取消。
- 保持现有测试风格；不扩大验证范围到生产。

## 方案比较

### A. 分阶段加固（已选）

- P0：降低默认匿名失败切换预算，重复 free-limit 429 早停，`proxyfile` 空列表报错。
- P1：持久化 free-limit / abuse 冷却，热重载和重启后恢复。
- P2：配置开关控制活跃池 v2，真实探测入池 + least-in-flight，失败后补池。

风险逐步释放；每阶段可独立测试和回滚，最后一步仍可默认关闭。

### B. 一次性实现完整活跃池

把活跃池、持久化、会话隔离、失败预算一起改。功能一次性到位，但回归面大，容易再次把延迟问题带回来，不选。

### C. 只做最小止血

只改失败预算和空文件保护。最快，但不解决重启后冷却丢失和出口质量问题，收益有限。

## 详细设计

### P0-1 收紧失败切换预算

- `defaultMaxAnonymousExits` 从 `8` 改为 `3`。`performance.max_anonymous_exits` 显式配置仍可覆盖默认值。
- 新增匿名 free-limit 轮换上限常量 `maxAnonymousFreeLimitRotations = 3`。在启用 `free_limit_rotation` 时，一次请求最多因 `FreeUsageLimitError` 轮换 3 个出口；达到上限后保留最后一个 429 和 `Retry-After` 返回，不再继续扫剩余出口。
- 该上限独立于 `performance.max_anonymous_exits`，因此即使旧配置把后者设为 16，重复额度耗尽响应也不会继续放大尝试次数。
- `#pool` 节点与 WARP 路径的既有重试语义不变。

### P0-2 空代理列表保护

- `resolveProxyFiles` 中，当配置了 `proxyfile`、文件解析结果为 0 条，且 `proxies` 没有显式条目时，返回错误，不再回退成 `["direct"]`。
- 显式配置了 `proxies`（例如 `["direct"]`）时仍允许空 `proxyfile`。
- 该错误在启动时阻止启动；在热重载时阻止本次配置生效，继续使用旧 runtime。
- 现有同步脚本已原子写文件；本项只防手工编辑、截断或空文件导致的静默直连暴露。

### P1 持久化出口冷却

- 新增状态文件：`<config_path>.exits.json`（`configPath` 为空时仅内存态，供测试和 `gateway.New` 直接调用使用）。加入 `.gitignore`，文档状态文件表补充该文件。
- 由 `RuntimeController` 创建并持有一个 `exitStateStore`，在启动时加载，并共享给后续热重载构建的新 Gateway；`New` 函数签名不变，由 runtime 在构建后绑定 store。
- 只持久化两类到期时间：
  - `freeLimitUntil`（`MarkFreeLimit`）
  - `blockedUntil`（abuse IP block）
  - 不持久化传输失败产生的短冷却和 `anonymousNode.failures`，避免把瞬时网络问题永久带入重启。
- 出口标识：
  - `direct`、`direct4`、`direct6` 使用字面名称；
  - 代理使用去掉密码后的规范化 URL（scheme、user、host、path 等）的 SHA-256，不落盘明文凭据。同一 host:port+user 在密码轮换后仍保持同一标识。
  - IPv6 `/64` 归一只用于 WARP 现有逻辑；静态代理无法在本地获知真实出口 IP，不以猜测替代代理路由标识。
- 状态结构带版本号，保存 `blocked_until` / `free_limit_until`（RFC3339 时间）。加载和保存时清理已过期条目；最多保留 4096 条，超出时优先丢弃最早到期的条目。
- 加载失败（缺失文件除外）、解析失败、写入失败都只记录 warn 日志，不阻止启动、不让请求失败；状态是优化缓存，不是正确性数据。
- 新 runtime 绑定 store 时，把仍未到期的记录写回对应 `proxyTransport` 的原子时间字段。标记冷却时同时更新内存原子值并原子写文件。
- 无 `Retry-After` 时维持现有 15 分钟默认冷却；每日重置兜底留待确认上游真实重置时间后再做。

### P2 额度感知的活跃池 v2

- 新配置项：`performance.anonymous_active_pool`（bool，默认 `false`）。开启后允许后台真实小请求探测，会消耗免费额度；`config.example.json`、README 和配置文档补充说明。
- 仅在匿名档启用且该开关为 true 时生效。池容量固定常量 16，不新增容量配置。
- 候选范围：非 `keysOnly`、非 `#pool` 的静态出口；按 `host:port` 分组轮转取候选，避免只验证文件前部的端口。`direct` 也算候选但按单个节点处理。
- 真实探测：
  - 选当前目录中可用的免费模型（优先未禁用记录），用现有 `probePayload` 生成最小请求，经该出口的 Bun client 发往匿名 v2 上游，使用新鲜请求身份。
  - 探测超时 20 秒；后台并发 4。
  - 2xx 且响应流/JSON 完整：加入活跃池。
  - `FreeUsageLimitError`：调用 `MarkFreeLimit` 冷却并持久化，不加入活跃池。
  - abuse IP block：调用 `markBlocked` 冷却并持久化，不加入活跃池。
  - 407 代理认证失败：进程内拉黑，不再作为候选。
  - 其他传输/HTTP 失败：不加入活跃池，设置该候选 5 分钟后再试。
  - `model_unavailable` 等全局模型错误：不归咎于出口，暂停本轮补池，下个周期再试。
- 分配：
  - 从活跃池中筛选当前可用（healthy、未冷却、未 blocked/freeLimit、未拉黑）的节点，选择在途请求数最少者；并列时选最久未使用，再按索引稳定排序。
  - 选中时增加在途计数并记录最近使用时间；该出口的本轮尝试结束后必须释放计数（包括错误和提前返回路径）。
  - 活跃池优先于旧的 session affinity 游标；活跃池为空或没有可用节点时回退到现有 `CursorForOffset` 全网扫描逻辑，保证启动和补池期间仍可服务。回退路径保留 session affinity 和 P0 的预算。
  - 活跃池只是出口选择偏好，不是独立重试通道。整次请求共享 P0 的同一套预算：静态出口总数仍受 `performance.max_anonymous_exits`（默认 3）限制，free-limit 轮换仍受 `maxAnonymousFreeLimitRotations=3` 限制。每次选择时优先从活跃池取可用节点；活跃池没有可用节点时再回退旧游标；无论从哪条路径选出，尝试次数都计入同一预算，预算耗尽即返回最后一个响应，不会遍历完整 16 个活跃节点。
- 补池与维护：
  - `StartAnonymousPoolMaintenance(ctx)` 随 runtime 启动/取消，与 `StartProxyHealthChecks` 并列启动。
  - 启动后立即补池，之后每 1 分钟检查一次；出口被移出活跃池时发送非阻塞唤醒信号。
  - 每轮补到 16 个可用节点即停；已拉黑、冷却中、`verifyAfter` 未到期的候选跳过。补池不足时保留已有节点。
  - 不对池内节点做周期性重验；由真实流量失败、额度 429、abuse block 触发淘汰和补池。这样避免持续消耗额度，也避免「可达即健康」误判。
- 调用失败处理沿用 `MarkFreeLimit`、`markBlocked`、`MarkFailure`；被冷却/拉黑的活跃节点在下一次分配时自动不可用，并触发异步补池。认证失败 407 的黑名单仅进程内，重启后重新探测。

## 测试范围

- P0：默认预算为 3；配置更大时 free-limit 轮换仍限制为 3；`proxyfile` 空且无显式 `proxies` 返回错误，有显式 `direct` 仍通过。
- P1：free-limit/blocked 标记写入状态文件；相同 store 绑定到新 Gateway 后冷却仍生效；过期记录清理；损坏文件不阻止启动；落盘内容不含代理凭据原文。
- P2：least-in-flight/最久未用选择顺序；在途计数释放；活跃池为空时回退旧游标；探测分类（成功、free-limit、abuse、传输失败、model_unavailable）对活跃池和冷却的影响；补池达到容量后停止；默认开关关闭时行为与当前完全一致。
- 回归：现有 `internal/gateway`、`internal/config` 测试中与默认 8、空 proxyfile 回退 direct 相关的用例按新行为更新。

验证命令：`go test ./internal/gateway ./internal/config ./internal/models`、`go build ./...`。

## 上线与验证顺序

1. 合入 P0 后可先观察单请求尝试次数、延迟和 429 返回是否收敛。
2. P1 无需配置即可生效；重启/热重载后核对冷却记录仍在。
3. P2 保持默认关闭；需要 A/B 时在测试配置中开启 `performance.anonymous_active_pool`，观察探测流量、额度消耗和请求延迟后再决定是否生产开启。

## 留给定实现者的决定

- 状态文件原子写可复用或仿照现有持久化实现；具体解码错误日志文案、状态结构内部字段名可由实现者按项目风格决定。
- 活跃池选择扫描与 `anonymousCursor` 的租约释放接口具体形态由实现者决定，但必须保证所有退出路径释放。
- 探测模型选择函数的具体优先顺序可按当前 catalog/availability API 调整，但全局模型不可用不能惩罚出口。
