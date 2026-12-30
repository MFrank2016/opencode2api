# 匿名代理活跃池 + LRU 实现计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 匿名出口维护容量 3000 的内存活跃池，池内按 LRU 分配，候选按端口轮转主动验证补位，407 永久拉黑。

**Architecture:** 在 `anonymousNodes` 内增加活跃池、按 `host:port` 交错排序的候选序列和互斥锁；`Next()` 优先从活跃池按 `lastUsed` 最小选节点，池内无可用时回退现有全量扫描；调用失败/407 淘汰节点，通过 `refill` 通知和 1 分钟 ticker 触发 `Gateway.refillAnonymousPool` 并发验证补充。`#pool` 不进活跃池，保留现有重试循环。

**Tech Stack:** Go 标准库（sync、sync/atomic、time、net/http），现有 `internal/httpx`、`internal/config`。

**Spec:** `docs/superpowers/specs/2026-12-30-anonymous-proxy-active-pool-lru.md`

## Global Constraints

- 常量：活跃池容量 `anonymousActivePoolSize = 3000`，验证并发 `anonymousVerifyConcurrency = 32`，维护周期 `anonymousPoolMaintenanceInterval = time.Minute`，验证失败冷却 `anonymousVerifyRetryCooldown = 5 * time.Minute`，验证目标 `proxyHealthCheckURL = "https://opencode.ai/"`，超时 `proxyHealthCheckTimeout = 10 * time.Second`。
- 不新增依赖、不新增配置项、不持久化黑名单。
- key 档代理分配/绑定/RebindProxy 不改；`#pool` 不参与活跃池。
- 保留现有 `performance.max_anonymous_exits`、`retry.max_attempts`、`free_limit_rotation` 语义。
- 验证命令仅 `go test ./internal/gateway ./internal/protocol` 和 `go build ./...`。

## Review Focus

- 诊断请求 `CursorForProxy`（relay pin）必须保持单出口，不能走 LRU/黑名单过滤（Task 2 测试）。
- 407 两种错误形态都能拉黑：`*httpx.ProxyConnectError` 与 net/http 的 `proxyconnect ... 407 Proxy Authentication Required` 文本（Task 3 测试）。
- 活跃池无可用时回退未验证候选中 healthy 的节点；回退也穷尽时 `Next()` 返回 nil 不 panic（Task 2 测试）。
- 并发 `Next()` 不得重复选中同一节点；refill 池满或 ctx 取消后 worker 能退出、不再探测（Task 2、Task 4 测试）。
- 验证失败冷却到期后候选可重新验证；已拉黑节点不再被探测（Task 4 测试）。

---

### Task 1: 活跃池数据结构与按端口轮转候选

**Files:**

- Modify: `internal/gateway/pool.go:93-151`
- Create: `internal/gateway/pool_active.go`
- Test: `internal/gateway/pool_active_test.go`

**Interfaces:**

- Consumes: 现有 `proxyTransport.name`、`proxyTransport.pool`、`config.ParseProxyEntry`。
- Produces:
  - 常量（`pool_active.go`）：`anonymousActivePoolSize = 3000`、`anonymousVerifyConcurrency = 32`、`anonymousVerifyRetryCooldown = 5 * time.Minute`、`anonymousPoolMaintenanceInterval = time.Minute`
  - `anonymousNode` 新字段：`index int`、`inActive atomic.Bool`、`lastUsed atomic.Uint64`、`blacklisted atomic.Bool`、`verifyAfter atomic.Int64`、`verifying atomic.Bool`
  - `anonymousNodes` 新字段：`mu sync.Mutex`、`active []*anonymousNode`、`candidates []*anonymousNode`、`candidatePos int`、`useSeq uint64`、`refill chan struct{}`
  - `func proxyHostKey(raw string) string`
  - `func interleaveCandidateNodes(nodes []*anonymousNode) []*anonymousNode`

- [ ] **Step 1: 写失败测试 `TestAnonymousCandidatesInterleaveByHostPort`**

在 `internal/gateway/pool_active_test.go`：

```go
package gateway

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestAnonymousCandidatesInterleaveByHostPort(t *testing.T) {
	raws := []string{
		"http://u@dc.decodo.com:10001",
		"http://u@dc.decodo.com:10001",
		"http://u@dc.decodo.com:10002",
		"http://u@dc.decodo.com:10002",
		"http://u@dc.decodo.com:10003",
		"http://u@resin:2260#pool",
		"http://u@dc.decodo.com:10001",
	}
	items := make([]*proxyTransport, 0, len(raws))
	for i, raw := range raws {
		proxy := &proxyTransport{index: i, name: raw, pool: strings.HasSuffix(raw, "#pool")}
		proxy.healthy.Store(true)
		items = append(items, proxy)
	}
	pool := anonymousPool(true, &proxyTransports{items: items}, 15*time.Second, anonymousBackoff{})

	got := make([]string, 0, len(pool.candidates))
	for _, node := range pool.candidates {
		got = append(got, node.proxy.name)
	}
	want := []string{
		"http://u@dc.decodo.com:10001",
		"http://u@dc.decodo.com:10002",
		"http://u@dc.decodo.com:10003",
		"http://u@dc.decodo.com:10001",
		"http://u@dc.decodo.com:10002",
		"http://u@dc.decodo.com:10001",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	if len(pool.nodes) != len(raws) {
		t.Fatalf("nodes = %d, want %d (nodes must still include #pool)", len(pool.nodes), len(raws))
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/gateway -run TestAnonymousCandidatesInterleaveByHostPort -v`
Expected: 编译失败，`pool.candidates undefined`。

- [ ] **Step 3: 实现字段、构造和轮转函数**

`internal/gateway/pool.go` 中：

- `anonymousNode` 增加 `index int`、`inActive atomic.Bool`、`lastUsed atomic.Uint64`、`blacklisted atomic.Bool`、`verifyAfter atomic.Int64`、`verifying atomic.Bool`。
- `anonymousNodes` 增加 `mu sync.Mutex`、`active []*anonymousNode`、`candidates []*anonymousNode`、`candidatePos int`、`useSeq uint64`、`refill chan struct{}`。
- `anonymousPool` 初始化 `refill: make(chan struct{}, 1)`；循环内用 `node := &anonymousNode{proxy: proxy, index: len(pool.nodes)}`；循环后收集 `!node.proxy.pool` 的静态节点调用 `interleaveCandidateNodes` 赋给 `pool.candidates`。

`internal/gateway/pool_active.go` 新增常量和：

```go
func proxyHostKey(raw string) string {
	clean, _ := config.ParseProxyEntry(raw)
	if u, err := url.Parse(clean); err == nil && u.Host != "" {
		return u.Host
	}
	return clean
}

func interleaveCandidateNodes(nodes []*anonymousNode) []*anonymousNode
```

`interleaveCandidateNodes` 按 `proxyHostKey(node.proxy.name)` 分组（组顺序=首次出现顺序，组内保持原顺序），逐轮从每组各取一个拼接，直到取完。

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/gateway -run TestAnonymousCandidatesInterleaveByHostPort -v`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/gateway/pool.go internal/gateway/pool_active.go internal/gateway/pool_active_test.go
git commit -m "feat: add anonymous active pool data structures and host-interleaved candidates"
```

---

### Task 2: 活跃池 LRU 选择与回退

**Files:**

- Modify: `internal/gateway/pool.go:199-227`（`CursorFor`/`CursorForOffset`）、`internal/gateway/pool.go:343-415`（`Next`）
- Modify: `internal/gateway/pool_active.go`
- Test: `internal/gateway/pool_active_test.go`

**Interfaces:**

- Consumes: Task 1 的节点字段与 `candidates`。
- Produces:
  - `func (p *anonymousNodes) addActive(node *anonymousNode) bool`
  - `func (p *anonymousNodes) nextActive(used []bool) *anonymousNode`
  - `func (p *anonymousNodes) activeCount() int`

- [ ] **Step 1: 写失败测试**

在 `internal/gateway/pool_active_test.go` 追加：

```go
func TestAnonymousActivePoolPicksLeastRecentlyUsed(t *testing.T) {
	pool, nodes := newTestAnonymousPool(t, 3, 15*time.Second)
	for _, node := range nodes {
		if !pool.addActive(node) {
			t.Fatalf("addActive(%s) = false", node.proxy.name)
		}
	}
	first := pool.CursorFor("a").Next()
	second := pool.CursorFor("b").Next()
	third := pool.CursorFor("c").Next()
	if first != nodes[0] || second != nodes[1] || third != nodes[2] {
		t.Fatalf("first picks = %v,%v,%v, want nodes[0..2]", first, second, third)
	}
	if fourth := pool.CursorFor("d").Next(); fourth != nodes[0] {
		t.Fatalf("fourth pick = %s, want least recently used nodes[0]", fourth.proxy.name)
	}
}

func TestAnonymousActivePoolConcurrentNextPicksDistinctNodes(t *testing.T) {
	const n = 50
	pool, nodes := newTestAnonymousPool(t, n, 15*time.Second)
	for _, node := range nodes {
		pool.addActive(node)
	}
	results := make(chan *anonymousNode, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results <- pool.CursorFor("").Next()
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	seen := make(map[*anonymousNode]bool, n)
	for node := range results {
		if node == nil {
			t.Fatal("Next() returned nil")
		}
		if seen[node] {
			t.Fatalf("node %s picked twice", node.proxy.name)
		}
		seen[node] = true
	}
}

func TestAnonymousNextFallsBackWhenActivePoolUnavailable(t *testing.T) {
	pool, nodes := newTestAnonymousPool(t, 2, 15*time.Second)
	nodes[0].blacklisted.Store(true)
	node := pool.CursorFor("").Next()
	if node == nil {
		t.Fatal("Next() returned nil")
	}
	if node == nodes[0] {
		t.Fatal("fallback returned blacklisted node")
	}
	if pinned := pool.CursorForProxy(nodes[0].proxy).Next(); pinned != nodes[0] {
		t.Fatal("diagnostic CursorForProxy must ignore blacklist/LRU")
	}
	// 活跃池有节点时优先走活跃池，不受回退影响
	pool2, nodes2 := newTestAnonymousPool(t, 2, 15*time.Second)
	pool2.addActive(nodes2[1])
	if got := pool2.CursorFor("x").Next(); got != nodes2[1] {
		t.Fatalf("Next() = %s, want active node %s", got.proxy.name, nodes2[1].proxy.name)
	}
	// 全部候选都不可用时返回 nil，不 panic
	pool3, nodes3 := newTestAnonymousPool(t, 1, 15*time.Second)
	nodes3[0].blacklisted.Store(true)
	if got := pool3.CursorFor("").Next(); got != nil {
		t.Fatalf("Next() = %s, want nil when every candidate is blacklisted", got.proxy.name)
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/gateway -run 'TestAnonymousActivePool|TestAnonymousNextFallsBack' -v`
Expected: 编译失败，`addActive`/`nextActive` 未定义。

- [ ] **Step 3: 实现 LRU 选择与回退**

`pool_active.go` 新增：

- `addActive(node *anonymousNode) bool`：锁内拒绝 `proxy == nil`、`proxy.pool`、已拉黑、`inActive` 已 true、`len(active) >= anonymousActivePoolSize`；设置 `inActive` 并追加。
- `nextActive(used []bool) *anonymousNode`：锁内遍历 `active`，跳过 `used[node.index]`、黑名单、`!proxy.healthy`、blocked/freeLimit/cooldown 未过期的节点，取 `lastUsed` 最小者；选中后 `p.useSeq++`、`node.lastUsed.Store(p.useSeq)`、`used[node.index] = true` 并返回。
- `activeCount() int`：锁内返回 `len(p.active)`。

`pool.go`：

- `CursorFor(_ string) anonymousCursor` 忽略 affinity，始终用 `p.next` 轮转起点；同步更新注释（不再有会话粘性）。
- `anonymousCursor.Next()`：在 `single` 分支和 `c.used` 初始化后先调 `c.pool.nextActive(c.used)`，非 nil 直接返回；之后走原有全量扫描回退。
- 回退的 `isBlocked` 增加 `node.blacklisted.Load()`。

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/gateway -run 'TestAnonymousActivePool|TestAnonymousNextFallsBack' -v`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/gateway/pool.go internal/gateway/pool_active.go internal/gateway/pool_active_test.go
git commit -m "feat: select anonymous exits by LRU from active pool with fallback"
```

---

### Task 3: 调用失败淘汰、407 永久拉黑与补位通知

**Files:**

- Modify: `internal/gateway/pool.go:470-524`（`MarkFreeLimit`/`MarkFailure`，新增 `MarkBlocked`）
- Modify: `internal/gateway/pool_active.go`
- Modify: `internal/gateway/upstream.go:686`
- Test: `internal/gateway/pool_active_test.go`

**Interfaces:**

- Consumes: Task 1-2 的 `active`/`inActive`/`refill`。
- Produces:
  - `func (p *anonymousNodes) removeActive(node *anonymousNode) bool`
  - `func (p *anonymousNodes) blacklist(node *anonymousNode)`
  - `func (p *anonymousNodes) notifyRefill()`
  - `func (p *anonymousNodes) MarkBlocked(node *anonymousNode, until time.Time)`
  - `func isProxyAuthRequired(err error) bool`

- [ ] **Step 1: 写失败测试**

在 `internal/gateway/pool_active_test.go` 追加（补充 import `errors`、`net/http`、`opencode2api/internal/httpx`）：

```go
func TestAnonymousMarkFailureEvictsFromActivePool(t *testing.T) {
	pool, nodes := newTestAnonymousPool(t, 2, 15*time.Second)
	pool.addActive(nodes[0])
	pool.addActive(nodes[1])

	pool.MarkFailure(nodes[0], responseWithStatus(http.StatusBadGateway), nil)
	if nodes[0].inActive.Load() {
		t.Fatal("502 kept node in active pool")
	}
	pool.MarkFailure(nodes[1], responseWithStatus(http.StatusForbidden), nil)
	if !nodes[1].inActive.Load() {
		t.Fatal("403 removed node from active pool")
	}
}

func TestAnonymousMarkFailureBlacklistsOn407(t *testing.T) {
	errs := []error{
		&httpx.ProxyConnectError{StatusCode: http.StatusProxyAuthRequired},
		errors.New("Get https://opencode.ai/: proxyconnect tcp: dial tcp: 407 Proxy Authentication Required"),
	}
	for _, err := range errs {
		pool, nodes := newTestAnonymousPool(t, 2, 15*time.Second)
		pool.addActive(nodes[0])
		pool.MarkFailure(nodes[0], nil, err)
		if !nodes[0].blacklisted.Load() {
			t.Fatalf("407 (%v) did not blacklist node", err)
		}
		if nodes[0].inActive.Load() {
			t.Fatalf("407 (%v) kept node in active pool", err)
		}
	}
}

func TestAnonymousMarkFreeLimitEvictsFromActivePool(t *testing.T) {
	pool, nodes := newTestAnonymousPool(t, 2, 15*time.Second)
	pool.addActive(nodes[0])
	pool.MarkFreeLimit(nodes[0], responseWithStatus(http.StatusTooManyRequests))
	if nodes[0].inActive.Load() {
		t.Fatal("free limit kept node in active pool")
	}
}

func TestAnonymousMarkBlockedEvictsFromActivePool(t *testing.T) {
	pool, nodes := newTestAnonymousPool(t, 2, 15*time.Second)
	pool.addActive(nodes[0])
	pool.MarkBlocked(nodes[0], time.Now().Add(time.Minute))
	if nodes[0].inActive.Load() {
		t.Fatal("abuse block kept node in active pool")
	}
	if !nodes[0].proxy.blocked(time.Now()) {
		t.Fatal("MarkBlocked did not set proxy blockedUntil")
	}
}

func TestAnonymousEvictionNotifiesRefill(t *testing.T) {
	pool, nodes := newTestAnonymousPool(t, 2, 15*time.Second)
	pool.addActive(nodes[0])
	pool.removeActive(nodes[0])
	select {
	case <-pool.refill:
	default:
		t.Fatal("eviction did not notify refill")
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/gateway -run 'TestAnonymousMark|TestAnonymousEviction' -v`
Expected: 编译失败或断言失败（`removeActive`/`MarkBlocked` 未定义、节点未被移出）。

- [ ] **Step 3: 实现淘汰与 407 拉黑**

- `pool_active.go`：
  - `removeActive`：锁内从 `active` 移除并 `inActive.Store(false)`；解锁后若移除成功调用 `notifyRefill()`。
  - `blacklist`：`node.blacklisted.Store(true)` 后 `removeActive(node)`。
  - `notifyRefill`：`p == nil || p.refill == nil` 直接返回；非阻塞 `select { case p.refill <- struct{}{}: default: }`。
  - `isProxyAuthRequired(err)`：`errors.As(err, &connectErr)` 且 `connectErr.StatusCode == http.StatusProxyAuthRequired`；或错误文本包含 `"407 Proxy Authentication Required"` 或 `"proxy refused CONNECT: HTTP 407"`。
- `pool.go`：
  - `MarkFailure`：在 `node.proxy.pool` 提前返回之后先判 `isProxyAuthRequired(err)`，命中则 `p.blacklist(node)` 并 return；冷却写入 `cooldownUntil` 后调用 `p.removeActive(node)`。401/403 提前返回路径保持不变。
  - `MarkFreeLimit`：写入 `cooldownUntil` 后调用 `p.removeActive(node)`。
  - 新增 `MarkBlocked(node *anonymousNode, until time.Time)`：`node.proxy.markBlocked(until)` 后 `p.removeActive(node)`。
- `upstream.go:686`：`node.proxy.markBlocked(time.Now().Add(g.freeTierBlockTTL()))` 改为 `g.anonymous.MarkBlocked(node, time.Now().Add(g.freeTierBlockTTL()))`。

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/gateway -run 'TestAnonymousMark|TestAnonymousEviction' -v`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/gateway/pool.go internal/gateway/pool_active.go internal/gateway/upstream.go internal/gateway/pool_active_test.go
git commit -m "feat: evict failed anonymous exits and blacklist 407 proxies"
```

---

### Task 4: 主动验证与定时补位维护

**Files:**

- Modify: `internal/gateway/pool.go:672-713`（`checkClaimedProxy` 抽出 `probeProxyRoute`）
- Modify: `internal/gateway/pool_active.go`
- Modify: `internal/gateway/runtime.go:312`
- Test: `internal/gateway/pool_active_test.go`

**Interfaces:**

- Consumes: Task 1-3 的 `candidates`、`nextCandidate` 依赖字段、`addActive`、`blacklist`、`verifyAfter`、`refill`、`MarkBlocked`。
- Produces:
  - `func probeProxyRoute(ctx context.Context, proxy *proxyTransport, target string, timeout time.Duration) error`
  - `anonymousNodes.probe func(context.Context, *anonymousNode) error`（测试覆盖钩子；nil 时走真实探测）
  - `func (p *anonymousNodes) nextCandidate(now time.Time) *anonymousNode`
  - `func (p *anonymousNodes) pruneActive(now time.Time)`
  - `func (g *Gateway) probeAnonymousNode(ctx context.Context, node *anonymousNode) error`
  - `func (g *Gateway) refillAnonymousPool(ctx context.Context)`
  - `func (g *Gateway) StartAnonymousPoolMaintenance(ctx context.Context)`

- [ ] **Step 1: 写失败测试**

在 `internal/gateway/pool_active_test.go` 追加（补充 import `context`、`io`、`log/slog`、`sync/atomic`）：

```go
func newTestActivePoolGateway(t *testing.T, n int, probe func(context.Context, *anonymousNode) error) (*Gateway, *anonymousNodes, []*anonymousNode) {
	t.Helper()
	pool, nodes := newTestAnonymousPool(t, n, 15*time.Second)
	pool.probe = probe
	g := &Gateway{anonymous: pool, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return g, pool, nodes
}

func TestRefillAnonymousPoolFillsToCapAndStops(t *testing.T) {
	var calls atomic.Int32
	g, pool, _ := newTestActivePoolGateway(t, anonymousActivePoolSize+5, func(context.Context, *anonymousNode) error {
		calls.Add(1)
		return nil
	})
	g.refillAnonymousPool(context.Background())
	if got := pool.activeCount(); got != anonymousActivePoolSize {
		t.Fatalf("activeCount = %d, want %d", got, anonymousActivePoolSize)
	}
	firstCalls := calls.Load()
	if firstCalls < anonymousActivePoolSize || firstCalls > anonymousActivePoolSize+anonymousVerifyConcurrency {
		t.Fatalf("probe calls = %d, want %d..%d", firstCalls, anonymousActivePoolSize, anonymousActivePoolSize+anonymousVerifyConcurrency)
	}
	g.refillAnonymousPool(context.Background())
	if got := calls.Load(); got != firstCalls {
		t.Fatalf("full pool probed again: calls = %d, want %d", got, firstCalls)
	}
}

func TestRefillAnonymousPoolBlacklists407(t *testing.T) {
	var calls atomic.Int32
	g, pool, nodes := newTestActivePoolGateway(t, 3, func(_ context.Context, node *anonymousNode) error {
		calls.Add(1)
		if node == nodes[0] {
			return &httpx.ProxyConnectError{StatusCode: http.StatusProxyAuthRequired}
		}
		return nil
	})
	g.refillAnonymousPool(context.Background())
	if !nodes[0].blacklisted.Load() || nodes[0].inActive.Load() {
		t.Fatal("407 candidate was not blacklisted and kept out of active pool")
	}
	if got := pool.activeCount(); got != 2 {
		t.Fatalf("activeCount = %d, want 2", got)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("first refill probe calls = %d, want 3", got)
	}
	g.refillAnonymousPool(context.Background())
	if got := calls.Load(); got != 3 {
		t.Fatalf("second refill probed blacklisted candidate: calls = %d, want 3", got)
	}
}

func TestRefillAnonymousPoolSkipsFailedVerificationUntilCooldown(t *testing.T) {
	var calls atomic.Int32
	g, pool, nodes := newTestActivePoolGateway(t, 1, func(context.Context, *anonymousNode) error {
		calls.Add(1)
		return errors.New("temporary proxy failure")
	})
	g.refillAnonymousPool(context.Background())
	if got := pool.activeCount(); got != 0 {
		t.Fatalf("activeCount = %d, want 0", got)
	}
	if nodes[0].verifyAfter.Load() <= time.Now().UnixNano() {
		t.Fatal("failed verification did not set verifyAfter cooldown")
	}
	g.refillAnonymousPool(context.Background())
	if got := calls.Load(); got != 1 {
		t.Fatalf("second refill re-probed cooling candidate: calls = %d, want 1", got)
	}
	nodes[0].verifyAfter.Store(time.Now().Add(-time.Second).UnixNano())
	g.refillAnonymousPool(context.Background())
	if got := calls.Load(); got != 2 {
		t.Fatalf("expired cooldown was not re-probed: calls = %d, want 2", got)
	}
}

func TestRefillAnonymousPoolSkipsCanceledContext(t *testing.T) {
	var calls atomic.Int32
	g, pool, _ := newTestActivePoolGateway(t, 1, func(context.Context, *anonymousNode) error {
		calls.Add(1)
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g.refillAnonymousPool(ctx)
	if calls.Load() != 0 || pool.activeCount() != 0 {
		t.Fatalf("canceled refill did work: calls=%d active=%d", calls.Load(), pool.activeCount())
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/gateway -run 'TestRefillAnonymousPool' -v`
Expected: 编译失败（`probe` 字段、`refillAnonymousPool` 未定义）。

- [ ] **Step 3: 实现验证与补位**

- `pool.go`：从 `checkClaimedProxy` 抽出 `probeProxyRoute(ctx, proxy, target, timeout) error`，保留原请求/响应逻辑（GET target、V2 UA、优先 `proxy.bun`、读取并关闭 body、返回 err）；`checkClaimedProxy` 调它后维持原 healthy/failed 判定。
- `pool_active.go` 新增：
  - `anonymousNodes` 增加 `probe func(context.Context, *anonymousNode) error` 字段（仅测试覆盖用）。
  - `nextCandidate(now time.Time) *anonymousNode`：锁内从 `candidatePos` 起最多扫 `len(candidates)` 个；跳过 `inActive`、`blacklisted`、`verifyAfter > now`、`proxy.blockedUntil > now`、`proxy.freeLimitUntil > now`，以及 `!node.verifying.CompareAndSwap(false, true)` 的候选；命中推进 `candidatePos` 并返回该节点。
  - `pruneActive(now time.Time)`：锁内过滤 `active`，移除 `blacklisted || !proxy.healthy || proxy.blockedUntil > now || proxy.freeLimitUntil > now || cooldownUntil > now` 的节点并清 `inActive`。
  - `Gateway.probeAnonymousNode(ctx, node) error`：`p.probe != nil` 时调用它，否则 `probeProxyRoute(ctx, node.proxy, proxyHealthCheckURL, proxyHealthCheckTimeout)`。
  - `Gateway.refillAnonymousPool(ctx)`：`p == nil || ctx.Err() != nil` 直接返回；`p.pruneActive(time.Now())`；`p.activeCount() >= anonymousActivePoolSize` 直接返回。用容量 `anonymousVerifyConcurrency` 的信号量 channel + `sync.WaitGroup` 循环派发 `nextCandidate`（`scanned` 上限为候选总数，`nextCandidate` 返回 nil、池满或 ctx 取消时停止）；每个 worker：`defer node.verifying.Store(false)`，调 `probeAnonymousNode`，成功则 `addActive`；非 ctx 取消的失败中，407 则 `blacklist` 并 `Warn`（`event="anonymous_proxy_blacklisted"`、`status`、脱敏 `proxy`），否则写 `verifyAfter = now + anonymousVerifyRetryCooldown`。`wg.Wait()` 后若有新增或拉黑，`Info` 日志 `event="anonymous_pool_refill"`，带 `active`、`added`、`blacklisted`、`duration_ms`。
  - `Gateway.StartAnonymousPoolMaintenance(ctx)`：`g == nil || g.anonymous == nil || len(g.anonymous.candidates) == 0` 直接返回；goroutine 先跑一次 `refillAnonymousPool(ctx)`，然后 `select` 监听 `ctx.Done()`、`time.NewTicker(anonymousPoolMaintenanceInterval)` 和 `g.anonymous.refill`，分别调用 `refillAnonymousPool(ctx)`。
- `runtime.go` 在 `StartProxyHealthChecks(runtimeCtx)` 后加 `runtime.gateway.StartAnonymousPoolMaintenance(runtimeCtx)`。

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/gateway -run 'TestRefillAnonymousPool' -v`
Expected: PASS。

- [ ] **Step 5: 运行完整验证**

Run: `go test ./internal/gateway ./internal/protocol && go build ./...`
Expected: PASS，无编译错误。

- [ ] **Step 6: 提交**

```bash
git add internal/gateway/pool.go internal/gateway/pool_active.go internal/gateway/runtime.go internal/gateway/pool_active_test.go
git commit -m "feat: verify and maintain anonymous active proxy pool on a schedule"
```
