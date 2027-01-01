package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"opencode2api/internal/config"
	"opencode2api/internal/httpx"
	"opencode2api/internal/identity"
	"opencode2api/internal/models"
	wire "opencode2api/internal/protocol"
)

type recordingRoundTripper struct {
	status int
	body   string
	header http.Header
	calls  atomic.Int32
	err    error
}

func (r *recordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls.Add(1)
	if r.err != nil {
		return nil, r.err
	}
	body := r.body
	if body == "" {
		body = "{}"
	}
	h := r.header
	if h == nil {
		h = make(http.Header)
	}
	return &http.Response{
		StatusCode: r.status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func newActiveGateway(t *testing.T, rts []*recordingRoundTripper, enabled bool) *Gateway {
	t.Helper()
	transports := &proxyTransports{}
	for i, rt := range rts {
		proxy := &proxyTransport{
			index:  i,
			name:   fmt.Sprintf("proxy-%d", i),
			client: &http.Client{Transport: rt},
			bun:    &http.Client{Transport: rt},
		}
		proxy.healthy.Store(true)
		transports.items = append(transports.items, proxy)
	}
	cfg := config.Config{}
	cfg.Upstream.Anonymous = "http://anonymous.test"
	cfg.Performance.AnonymousActivePool = enabled
	return &Gateway{
		cfg:        cfg,
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		transports: transports,
		anonymous:  anonymousPool(true, transports, 15*time.Second, anonymousBackoff{}),
		catalog:    models.Catalog(config.TierZen, nil),
	}
}

func activeTestCatalog() *models.ModelCatalog {
	catalog := models.Catalog(config.TierZen, nil)
	catalog.ReplaceWithCapabilities(
		[]string{"test-free"},
		nil,
		map[config.Tier]map[string]wire.Protocol{
			config.TierZen: {"test-free": wire.Chat},
		},
		nil,
		nil,
	)
	return catalog
}

func activeRequestIDs() identity.RequestIDs {
	return identity.RequestIDs{Session: "ses_0123456789abcdefghijklmnop", Request: "req_test", Project: "proj"}
}

func runActiveAnonymousRequest(t *testing.T, g *Gateway) (int, int) {
	t.Helper()
	ctx := WithDiagnosticRequest(context.Background())
	route := models.Route{ID: "test-free", Tier: config.TierZen, Protocol: wire.Chat, Anonymous: true}
	bodies := map[config.Tier][]byte{
		config.TierZen: []byte(`{"model":"test-free","messages":[{"role":"user","content":"hi"}]}`),
	}
	resp, err, attempts := g.doAnonymousUpstream(ctx, route, bodies, activeRequestIDs(), 0)
	if err != nil {
		t.Fatalf("doAnonymousUpstream returned error: %v", err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	return status, attempts
}

func TestActivePoolSelectsLeastInflightThenOldest(t *testing.T) {
	pool, nodes := newTestAnonymousPool(t, 3, 15*time.Second)
	for _, node := range nodes {
		if !pool.activeAdd(node) {
			t.Fatalf("activeAdd(%s) failed", node.proxy.name)
		}
	}
	nodes[0].inflight.Store(1)
	nodes[1].lastUsed.Store(20)
	nodes[2].lastUsed.Store(10)
	now := time.Unix(100, 0)

	chosen, release := pool.acquireActive(now, nil)
	if chosen != nodes[2] {
		t.Fatalf("chosen = %v, want least-recently used node 2", chosen)
	}
	if chosen.inflight.Load() != 1 || chosen.lastUsed.Load() != now.UnixNano() {
		t.Fatalf("chosen state inflight=%d lastUsed=%d, want 1 and %d", chosen.inflight.Load(), chosen.lastUsed.Load(), now.UnixNano())
	}
	release()
	release()
	if chosen.inflight.Load() != 0 {
		t.Fatalf("inflight after double release = %d, want 0", chosen.inflight.Load())
	}

	chosen, release = pool.acquireActive(now, nil)
	if chosen != nodes[1] {
		t.Fatalf("second chosen = %v, want node 1", chosen)
	}
	release()

	fresh, freshNodes := newTestAnonymousPool(t, 2, 15*time.Second)
	for _, node := range freshNodes {
		fresh.activeAdd(node)
	}
	chosen, release = fresh.acquireActive(now, nil)
	if chosen != freshNodes[0] {
		t.Fatalf("tie chosen = %v, want lowest proxy index", chosen)
	}
	release()
}

func TestActivePoolSkipsCooledBlockedAndUnhealthyNodes(t *testing.T) {
	pool, nodes := newTestAnonymousPool(t, 4, 15*time.Second)
	for _, node := range nodes {
		pool.activeAdd(node)
	}
	now := time.Now()
	pool.MarkFreeLimit(nodes[0], nil)
	if pool.isActive(nodes[0]) {
		t.Fatal("free-limit node stayed in the active pool")
	}
	if node, release := pool.acquireActive(now, map[*anonymousNode]bool{nodes[1]: true, nodes[2]: true, nodes[3]: true}); node != nil {
		release()
		t.Fatal("excluded active nodes were still selected")
	}
	nodes[1].proxy.markBlocked(now.Add(time.Hour))
	nodes[2].proxy.healthy.Store(false)
	pool.MarkFailure(nodes[3], responseWithStatus(http.StatusInternalServerError), nil)
	for _, node := range nodes {
		if chosen, release := pool.acquireActive(now, map[*anonymousNode]bool{nodes[0]: true, nodes[1]: true, nodes[2]: true, nodes[3]: true}); chosen != nil {
			release()
			t.Fatalf("excluded node %s was selected", node.proxy.name)
		}
	}
	if chosen, release := pool.acquireActive(now, nil); chosen != nil {
		release()
		t.Fatalf("unavailable node %s was selected", chosen.proxy.name)
	}
}

func TestActivePoolPrefersVerifiedExit(t *testing.T) {
	first := &recordingRoundTripper{status: http.StatusOK}
	second := &recordingRoundTripper{status: http.StatusOK}
	g := newActiveGateway(t, []*recordingRoundTripper{first, second}, true)
	if !g.anonymous.activeAdd(g.anonymous.nodes[1]) {
		t.Fatal("could not activate node 1")
	}
	status, attempts := runActiveAnonymousRequest(t, g)
	if status != http.StatusOK || attempts != 1 {
		t.Fatalf("status=%d attempts=%d, want 200 and 1", status, attempts)
	}
	if first.calls.Load() != 0 || second.calls.Load() != 1 {
		t.Fatalf("calls first=%d second=%d, want 0 and 1", first.calls.Load(), second.calls.Load())
	}
	if inflight := g.anonymous.nodes[1].inflight.Load(); inflight != 0 {
		t.Fatalf("inflight after success = %d, want 0", inflight)
	}
}

func TestActivePoolSharesPerRequestExitBudget(t *testing.T) {
	rts := make([]*recordingRoundTripper, 10)
	for i := range rts {
		rts[i] = &recordingRoundTripper{status: http.StatusTooManyRequests}
	}
	g := newActiveGateway(t, rts, true)
	for _, node := range g.anonymous.nodes {
		g.anonymous.activeAdd(node)
	}
	status, attempts := runActiveAnonymousRequest(t, g)
	if status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", status)
	}
	if attempts != defaultMaxAnonymousExits {
		t.Fatalf("attempts = %d, want %d", attempts, defaultMaxAnonymousExits)
	}
	total := int32(0)
	for _, rt := range rts {
		total += rt.calls.Load()
	}
	if total != defaultMaxAnonymousExits {
		t.Fatalf("upstream calls = %d, want %d", total, defaultMaxAnonymousExits)
	}
	for _, node := range g.anonymous.nodes {
		if inflight := node.inflight.Load(); inflight != 0 {
			t.Fatalf("inflight after failed request = %d, want 0", inflight)
		}
	}
}

type cancelWaitRoundTripper struct{}

func (cancelWaitRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestActivePoolReleasesInflightOnContextCancel(t *testing.T) {
	g := newActiveGateway(t, []*recordingRoundTripper{{}}, true)
	rt := cancelWaitRoundTripper{}
	g.transports.items[0].client = &http.Client{Transport: rt}
	g.transports.items[0].bun = &http.Client{Transport: rt}
	if !g.anonymous.activeAdd(g.anonymous.nodes[0]) {
		t.Fatal("could not activate node 0")
	}
	ctx, cancel := context.WithCancel(WithDiagnosticRequest(context.Background()))
	route := models.Route{ID: "test-free", Tier: config.TierZen, Protocol: wire.Chat, Anonymous: true}
	bodies := map[config.Tier][]byte{
		config.TierZen: []byte(`{"model":"test-free","messages":[{"role":"user","content":"hi"}]}`),
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	_, _, _ = g.doAnonymousUpstream(ctx, route, bodies, activeRequestIDs(), 0)
	if inflight := g.anonymous.nodes[0].inflight.Load(); inflight != 0 {
		t.Fatalf("inflight after context cancel = %d, want 0", inflight)
	}
}

func TestActivePoolFallsBackToCursorWhenEmpty(t *testing.T) {
	first := &recordingRoundTripper{status: http.StatusOK}
	second := &recordingRoundTripper{status: http.StatusOK}
	g := newActiveGateway(t, []*recordingRoundTripper{first, second}, true)
	status, attempts := runActiveAnonymousRequest(t, g)
	if status != http.StatusOK || attempts != 1 {
		t.Fatalf("status=%d attempts=%d, want 200 and 1", status, attempts)
	}
	if first.calls.Load()+second.calls.Load() != 1 {
		t.Fatalf("cursor fallback made %d calls, want 1", first.calls.Load()+second.calls.Load())
	}
}

func TestRefillActivePoolSkipsIneligibleAndStopsAtCapacity(t *testing.T) {
	g := newActiveGateway(t, []*recordingRoundTripper{{}, {}, {}, {}}, true)
	g.catalog = activeTestCatalog()
	g.anonymous.nodes[1].proxy.markFreeLimit(time.Now().Add(time.Hour))
	g.anonymous.nodes[2].proxy.authFailed.Store(true)
	outcomes := map[*anonymousNode]exitProbeOutcome{
		g.anonymous.nodes[0]: exitProbeOK,
		g.anonymous.nodes[3]: exitProbeRetryLater,
	}
	var calls atomic.Int32
	g.probeExitFn = func(_ context.Context, node *anonymousNode, model string, protocol wire.Protocol) exitProbeOutcome {
		if model != "test-free" || protocol != wire.Chat {
			t.Errorf("probe model=%q protocol=%q, want test-free and chat", model, protocol)
		}
		calls.Add(1)
		return outcomes[node]
	}
	g.refillAnonymousActivePool(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("probe calls = %d, want 2 eligible candidates", calls.Load())
	}
	if !g.anonymous.isActive(g.anonymous.nodes[0]) {
		t.Fatal("successful probe did not add the node")
	}
	if g.anonymous.isActive(g.anonymous.nodes[1]) || g.anonymous.isActive(g.anonymous.nodes[2]) {
		t.Fatal("ineligible nodes entered the active pool")
	}
	now := time.Now().UnixNano()
	if until := g.anonymous.nodes[3].verifyAfter.Load(); until <= now || until > now+int64(anonymousActiveRetryCooldown)+int64(time.Second) {
		t.Fatalf("verifyAfter = %d, want about %v from now", until, anonymousActiveRetryCooldown)
	}
	g.refillAnonymousActivePool(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("second refill probed %d candidates, want none", calls.Load()-2)
	}
}

func TestRefillActivePoolCapsAtSixteen(t *testing.T) {
	rts := make([]*recordingRoundTripper, 20)
	for i := range rts {
		rts[i] = &recordingRoundTripper{}
	}
	g := newActiveGateway(t, rts, true)
	g.catalog = activeTestCatalog()
	var calls atomic.Int32
	g.probeExitFn = func(context.Context, *anonymousNode, string, wire.Protocol) exitProbeOutcome {
		calls.Add(1)
		return exitProbeOK
	}
	g.refillAnonymousActivePool(context.Background())
	if calls.Load() != anonymousActivePoolSize {
		t.Fatalf("probe calls = %d, want %d", calls.Load(), anonymousActivePoolSize)
	}
	if got := g.anonymous.activeUsableCount(time.Now()); got != anonymousActivePoolSize {
		t.Fatalf("active nodes = %d, want %d", got, anonymousActivePoolSize)
	}
}

func TestRefillActivePoolStopsRoundOnModelUnavailable(t *testing.T) {
	rts := make([]*recordingRoundTripper, 10)
	for i := range rts {
		rts[i] = &recordingRoundTripper{}
	}
	g := newActiveGateway(t, rts, true)
	g.catalog = activeTestCatalog()
	var calls atomic.Int32
	g.probeExitFn = func(context.Context, *anonymousNode, string, wire.Protocol) exitProbeOutcome {
		calls.Add(1)
		return exitProbeModelUnavailable
	}
	g.refillAnonymousActivePool(context.Background())
	if calls.Load() == 0 || calls.Load() >= int32(len(rts)) {
		t.Fatalf("probe calls = %d, want the round to stop early", calls.Load())
	}
	if got := g.anonymous.activeUsableCount(time.Now()); got != 0 {
		t.Fatalf("active nodes = %d, want 0", got)
	}
}

func TestActivePoolMaintenanceDisabledMakesNoProbes(t *testing.T) {
	g := newActiveGateway(t, []*recordingRoundTripper{{}}, false)
	g.catalog = activeTestCatalog()
	var calls atomic.Int32
	g.probeExitFn = func(context.Context, *anonymousNode, string, wire.Protocol) exitProbeOutcome {
		calls.Add(1)
		return exitProbeOK
	}
	g.refillAnonymousActivePool(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g.StartAnonymousPoolMaintenance(ctx)
	time.Sleep(30 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("disabled active pool made %d probe calls", calls.Load())
	}
}

func TestActivePoolMaintenanceRefillsAfterDropAndStopsWithContext(t *testing.T) {
	g := newActiveGateway(t, []*recordingRoundTripper{{}, {}}, true)
	g.catalog = activeTestCatalog()
	probed := make(chan struct{}, 8)
	g.probeExitFn = func(context.Context, *anonymousNode, string, wire.Protocol) exitProbeOutcome {
		select {
		case probed <- struct{}{}:
		default:
		}
		return exitProbeOK
	}
	if !g.anonymous.activeAdd(g.anonymous.nodes[0]) {
		t.Fatal("could not seed active node")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g.StartAnonymousPoolMaintenance(ctx)
	select {
	case <-probed:
	case <-time.After(2 * time.Second):
		t.Fatal("initial refill did not probe the missing exit")
	}
	deadline := time.Now().Add(2 * time.Second)
	for g.anonymous.activeUsableCount(time.Now()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("initial refill did not fill the active pool")
		}
		time.Sleep(5 * time.Millisecond)
	}
	g.anonymous.dropActive(g.anonymous.nodes[1])
	select {
	case <-probed:
	case <-time.After(2 * time.Second):
		t.Fatal("dropping an active node did not trigger a refill")
	}
	cancel()
	time.Sleep(30 * time.Millisecond)
	drain := func() int {
		n := 0
		for {
			select {
			case <-probed:
				n++
			default:
				return n
			}
		}
	}
	_ = drain()
	time.Sleep(50 * time.Millisecond)
	if n := drain(); n != 0 {
		t.Fatalf("maintenance probed %d times after context cancellation", n)
	}
}

func TestProbeAnonymousExitOutcomes(t *testing.T) {
	abuseBody := `{"error":{"message":"abusive traffic from this IP address"}}`
	unavailableBody := `{"error":{"code":"model_not_found","message":"unknown model"}}`
	cases := []struct {
		name         string
		status       int
		body         string
		header       http.Header
		err          error
		want         exitProbeOutcome
		wantFree     bool
		wantBlocked  bool
		wantAuthFail bool
		wantRetry    bool
	}{
		{name: "ok", status: http.StatusOK, body: `{"choices":[{"message":{"content":"ok"}}]}`, want: exitProbeOK},
		{name: "ok sse", status: http.StatusOK, body: "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\ndata: [DONE]\n\n", header: http.Header{"Content-Type": {"text/event-stream"}}, want: exitProbeOK},
		{name: "free limit", status: http.StatusTooManyRequests, body: freeLimitBody, header: http.Header{"Retry-After": {"300"}}, want: exitProbeFreeLimit, wantFree: true},
		{name: "abuse block", status: http.StatusForbidden, body: abuseBody, want: exitProbeBlocked, wantBlocked: true},
		{name: "proxy auth", status: http.StatusProxyAuthRequired, body: "{}", want: exitProbeAuthFailed, wantAuthFail: true},
		{name: "proxy connect auth", err: &httpx.ProxyConnectError{StatusCode: http.StatusProxyAuthRequired}, want: exitProbeAuthFailed, wantAuthFail: true},
		{name: "model unavailable", status: http.StatusNotFound, body: unavailableBody, want: exitProbeModelUnavailable},
		{name: "server error", status: http.StatusInternalServerError, body: "{}", want: exitProbeRetryLater, wantRetry: true},
		{name: "transport error", err: errors.New("dial failed"), want: exitProbeRetryLater, wantRetry: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := &recordingRoundTripper{status: tc.status, body: tc.body, header: tc.header, err: tc.err}
			g, node := newProbeGateway(t, rt)
			beforeUntil := g.anonymous.breakerUntil.Load()
			beforeStrikes := g.anonymous.breakerStrikes.Load()
			beforeConsecutive := g.anonymous.consecutive.Load()
			got := g.probeAnonymousExit(context.Background(), node, "test-free", wire.Chat)
			if got != tc.want {
				t.Fatalf("outcome = %v, want %v", got, tc.want)
			}
			now := time.Now()
			if node.proxy.freeLimitBlocked(now) != tc.wantFree {
				t.Fatalf("freeLimitBlocked = %v, want %v", node.proxy.freeLimitBlocked(now), tc.wantFree)
			}
			if node.proxy.blocked(now) != tc.wantBlocked {
				t.Fatalf("blocked = %v, want %v", node.proxy.blocked(now), tc.wantBlocked)
			}
			if node.proxy.authFailed.Load() != tc.wantAuthFail {
				t.Fatalf("authFailed = %v, want %v", node.proxy.authFailed.Load(), tc.wantAuthFail)
			}
			verifyAfter := node.verifyAfter.Load()
			if tc.wantRetry {
				if verifyAfter <= now.UnixNano() {
					t.Fatal("retry-later outcome did not set verifyAfter")
				}
			} else if verifyAfter != 0 {
				t.Fatalf("verifyAfter = %d, want 0", verifyAfter)
			}
			if g.anonymous.breakerUntil.Load() != beforeUntil || g.anonymous.breakerStrikes.Load() != beforeStrikes || g.anonymous.consecutive.Load() != beforeConsecutive {
				t.Fatal("active-pool probe changed the anonymous circuit breaker")
			}
		})
	}
}

func newProbeGateway(t *testing.T, rt http.RoundTripper) (*Gateway, *anonymousNode) {
	t.Helper()
	proxy := &proxyTransport{
		index:  0,
		name:   "proxy-0",
		client: &http.Client{Transport: rt},
		bun:    &http.Client{Transport: rt},
	}
	proxy.healthy.Store(true)
	transports := &proxyTransports{items: []*proxyTransport{proxy}}
	cfg := config.Config{}
	cfg.Upstream.Anonymous = "http://anonymous.test"
	g := &Gateway{
		cfg:        cfg,
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		transports: transports,
		anonymous:  anonymousPool(true, transports, 15*time.Second, anonymousBackoff{}),
		catalog:    models.Catalog(config.TierZen, nil),
	}
	return g, g.anonymous.nodes[0]
}
