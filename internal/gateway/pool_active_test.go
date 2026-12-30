package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"opencode2api/internal/httpx"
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

func TestAnonymousActivePoolPicksLeastRecentlyUsed(t *testing.T) {
	pool, nodes := newTestAnonymousPool(t, 3, 15*time.Second)
	for _, node := range nodes {
		if !pool.addActive(node) {
			t.Fatalf("addActive(%s) = false", node.proxy.name)
		}
	}
	firstCursor, secondCursor, thirdCursor, fourthCursor := pool.CursorFor("a"), pool.CursorFor("b"), pool.CursorFor("c"), pool.CursorFor("d")
	first := firstCursor.Next()
	second := secondCursor.Next()
	third := thirdCursor.Next()
	if first != nodes[0] || second != nodes[1] || third != nodes[2] {
		t.Fatalf("first picks = %v,%v,%v, want nodes[0..2]", first, second, third)
	}
	if fourth := fourthCursor.Next(); fourth != nodes[0] {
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
			cursor := pool.CursorFor("")
			results <- cursor.Next()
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
	cursor := pool.CursorFor("")
	node := cursor.Next()
	if node == nil {
		t.Fatal("Next() returned nil")
	}
	if node == nodes[0] {
		t.Fatal("fallback returned blacklisted node")
	}
	pinnedCursor := pool.CursorForProxy(nodes[0].proxy)
	if pinned := pinnedCursor.Next(); pinned != nodes[0] {
		t.Fatal("diagnostic CursorForProxy must ignore blacklist/LRU")
	}
	// 活跃池有节点时优先走活跃池，不受回退影响
	pool2, nodes2 := newTestAnonymousPool(t, 2, 15*time.Second)
	pool2.addActive(nodes2[1])
	activeCursor := pool2.CursorFor("x")
	if got := activeCursor.Next(); got != nodes2[1] {
		t.Fatalf("Next() = %s, want active node %s", got.proxy.name, nodes2[1].proxy.name)
	}
	// 全部候选都不可用时返回 nil，不 panic
	pool3, nodes3 := newTestAnonymousPool(t, 1, 15*time.Second)
	nodes3[0].blacklisted.Store(true)
	emptyCursor := pool3.CursorFor("")
	if got := emptyCursor.Next(); got != nil {
		t.Fatalf("Next() = %s, want nil when every candidate is blacklisted", got.proxy.name)
	}
}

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
	g, pool, nodes := newTestActivePoolGateway(t, 3, nil)
	pool.probe = func(_ context.Context, node *anonymousNode) error {
		calls.Add(1)
		if node == nodes[0] {
			return &httpx.ProxyConnectError{StatusCode: http.StatusProxyAuthRequired}
		}
		return nil
	}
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
