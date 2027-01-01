package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"opencode2api/internal/config"
	"opencode2api/internal/httpx"
	"opencode2api/internal/identity"
	"opencode2api/internal/models"
	wire "opencode2api/internal/protocol"
)

const (
	anonymousActivePoolSize              = 16
	anonymousActiveProbeConcurrency      = 4
	anonymousActiveProbeTimeout          = 20 * time.Second
	anonymousActiveRetryCooldown         = 5 * time.Minute
	anonymousActivePoolMaintenancePeriod = time.Minute
)

type exitProbeOutcome int

type releaseBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *releaseBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}

const (
	exitProbeOK exitProbeOutcome = iota
	exitProbeFreeLimit
	exitProbeBlocked
	exitProbeAuthFailed
	exitProbeModelUnavailable
	exitProbeRetryLater
)

func activeNodeAvailable(node *anonymousNode, now time.Time) bool {
	if node == nil || node.proxy == nil {
		return false
	}
	proxy := node.proxy
	return !proxy.keysOnly && !proxy.pool && !proxy.authFailed.Load() && proxy.healthy.Load() &&
		!proxy.blocked(now) && !proxy.freeLimitBlocked(now) && node.cooldownUntil.Load() <= now.UnixNano()
}

func proxyHostKey(proxy *proxyTransport) string {
	clean, _ := config.ParseProxyEntry(proxy.name)
	if config.DirectNetwork(clean) != "" {
		return clean
	}
	if u, err := url.Parse(clean); err == nil && u.Host != "" {
		return u.Host
	}
	return clean
}

func interleaveActiveCandidates(nodes []*anonymousNode) []*anonymousNode {
	if len(nodes) == 0 {
		return nil
	}
	order := make([]string, 0)
	groups := make(map[string][]*anonymousNode)
	for _, node := range nodes {
		key := proxyHostKey(node.proxy)
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], node)
	}
	out := make([]*anonymousNode, 0, len(nodes))
	for i := 0; ; i++ {
		added := false
		for _, key := range order {
			if i < len(groups[key]) {
				out = append(out, groups[key][i])
				added = true
			}
		}
		if !added {
			return out
		}
	}
}

func activeCandidateNodes(p *anonymousNodes) []*anonymousNode {
	if p == nil {
		return nil
	}
	eligible := make([]*anonymousNode, 0, len(p.nodes))
	for _, node := range p.nodes {
		if node == nil || node.proxy == nil || node.proxy.keysOnly || node.proxy.pool || node.proxy.authFailed.Load() || !node.proxy.healthy.Load() {
			continue
		}
		eligible = append(eligible, node)
	}
	return interleaveActiveCandidates(eligible)
}

func (p *anonymousNodes) pruneActiveLocked(now time.Time) {
	for node := range p.active {
		if !activeNodeAvailable(node, now) {
			delete(p.active, node)
		}
	}
}

func (p *anonymousNodes) activeUsableCount(now time.Time) int {
	if p == nil {
		return 0
	}
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	p.pruneActiveLocked(now)
	return len(p.active)
}

func (p *anonymousNodes) activeAdd(node *anonymousNode) bool {
	if p == nil || node == nil || p.active == nil {
		return false
	}
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	now := time.Now()
	if !activeNodeAvailable(node, now) {
		return false
	}
	if p.active[node] {
		return true
	}
	p.pruneActiveLocked(now)
	if len(p.active) >= anonymousActivePoolSize {
		return false
	}
	p.active[node] = true
	return true
}

func (p *anonymousNodes) dropActive(node *anonymousNode) {
	if p == nil || node == nil {
		return
	}
	p.activeMu.Lock()
	_, ok := p.active[node]
	if ok {
		delete(p.active, node)
	}
	p.activeMu.Unlock()
	if ok {
		p.requestActiveRefill()
	}
}

func (p *anonymousNodes) isActive(node *anonymousNode) bool {
	if p == nil || node == nil {
		return false
	}
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	return p.active[node]
}

func (p *anonymousNodes) requestActiveRefill() {
	if p == nil || p.activeWake == nil {
		return
	}
	select {
	case p.activeWake <- struct{}{}:
	default:
	}
}

func (p *anonymousNodes) acquireActive(now time.Time, exclude map[*anonymousNode]bool) (*anonymousNode, func()) {
	if p == nil {
		return nil, nil
	}
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	var chosen *anonymousNode
	var chosenInflight, chosenLast int64
	for _, node := range p.nodes {
		if !p.active[node] || exclude[node] || !activeNodeAvailable(node, now) {
			continue
		}
		inflight := node.inflight.Load()
		last := node.lastUsed.Load()
		if chosen == nil || inflight < chosenInflight || (inflight == chosenInflight && last < chosenLast) {
			chosen, chosenInflight, chosenLast = node, inflight, last
		}
	}
	if chosen == nil {
		return nil, nil
	}
	chosen.inflight.Add(1)
	chosen.lastUsed.Store(now.UnixNano())
	var once sync.Once
	return chosen, func() {
		once.Do(func() { chosen.inflight.Add(-1) })
	}
}

func (g *Gateway) activePoolEnabled() bool {
	return g != nil && g.cfg.Performance.AnonymousActivePool && g.anonymous != nil
}

func (g *Gateway) StartAnonymousPoolMaintenance(ctx context.Context) {
	if !g.activePoolEnabled() {
		return
	}
	select {
	case <-g.anonymous.activeWake:
	default:
	}
	go func() {
		g.refillAnonymousActivePool(ctx)
		ticker := time.NewTicker(anonymousActivePoolMaintenancePeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-g.anonymous.activeWake:
				g.refillAnonymousActivePool(ctx)
			case <-ticker.C:
				g.refillAnonymousActivePool(ctx)
			}
		}
	}()
}

func (g *Gateway) activeProbeModel() (string, wire.Protocol, bool) {
	if g == nil || g.catalog == nil {
		return "", "", false
	}
	hasKeys := g.zenNodes != nil && g.zenNodes.Len() > 0
	for _, model := range g.catalog.List() {
		if !g.catalog.IsFreeModel(model) || !g.catalog.Supported(model) {
			continue
		}
		if g.availability != nil && g.availability.Get(model).Disabled {
			continue
		}
		d := g.catalog.Diagnostic(model, wire.Chat, hasKeys, false, g.cfg.Anonymous)
		if !d.AvailableZen {
			continue
		}
		return model, d.NativeProtocols[config.TierZen], true
	}
	return "", "", false
}

func (g *Gateway) probeActiveExit(ctx context.Context, node *anonymousNode, model string, protocol wire.Protocol) exitProbeOutcome {
	if g.probeExitFn != nil {
		return g.probeExitFn(ctx, node, model, protocol)
	}
	return g.probeAnonymousExit(ctx, node, model, protocol)
}

func (g *Gateway) refillAnonymousActivePool(ctx context.Context) {
	if !g.activePoolEnabled() || ctx.Err() != nil {
		return
	}
	model, protocol, ok := g.activeProbeModel()
	if !ok {
		return
	}
	candidates := activeCandidateNodes(g.anonymous)
	if len(candidates) == 0 {
		return
	}
	cycleCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stop atomic.Bool
	sem := make(chan struct{}, anonymousActiveProbeConcurrency)
	var wg sync.WaitGroup
	now := time.Now()
	reserved := g.anonymous.activeUsableCount(now)
submit:
	for _, node := range candidates {
		if cycleCtx.Err() != nil || stop.Load() {
			break
		}
		now := time.Now()
		if node.verifyAfter.Load() > now.UnixNano() || g.anonymous.isActive(node) || !activeNodeAvailable(node, now) {
			continue
		}
		if reserved >= anonymousActivePoolSize {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-cycleCtx.Done():
			break submit
		}
		if cycleCtx.Err() != nil {
			<-sem
			break
		}
		reserved++
		wg.Add(1)
		go func(node *anonymousNode) {
			defer wg.Done()
			defer func() { <-sem }()
			outcome := g.probeActiveExit(cycleCtx, node, model, protocol)
			if cycleCtx.Err() != nil && outcome != exitProbeModelUnavailable {
				return
			}
			switch outcome {
			case exitProbeOK:
				g.anonymous.activeAdd(node)
			case exitProbeModelUnavailable:
				stop.Store(true)
				cancel()
			case exitProbeRetryLater:
				node.verifyAfter.Store(time.Now().Add(anonymousActiveRetryCooldown).UnixNano())
			}
		}(node)
	}
	wg.Wait()
}

func isProxyAuthFailure(err error) bool {
	var connectError *httpx.ProxyConnectError
	return errors.As(err, &connectError) && connectError.StatusCode == http.StatusProxyAuthRequired
}

func (g *Gateway) markExitRetryLater(node *anonymousNode) exitProbeOutcome {
	if node != nil {
		node.verifyAfter.Store(time.Now().Add(anonymousActiveRetryCooldown).UnixNano())
	}
	return exitProbeRetryLater
}

func (g *Gateway) probeAnonymousExit(parent context.Context, node *anonymousNode, model string, protocol wire.Protocol) exitProbeOutcome {
	if node == nil || node.proxy == nil || g == nil || g.anonymous == nil {
		return exitProbeRetryLater
	}
	upstreams := g.anonymousUpstreams()
	if len(upstreams) == 0 {
		return g.markExitRetryLater(node)
	}
	baseURL := upstreams[0]
	payload, err := probePayload(model, protocol, "", models.IsV1Upstream(baseURL), g.cfg.Upstream.PromptEnvironment)
	if err != nil {
		return exitProbeModelUnavailable
	}
	ctx, cancel := context.WithTimeout(parent, anonymousActiveProbeTimeout)
	defer cancel()
	ids := probeRequestIDs()
	ids.Request = identity.RandomID("req", 16)
	req, err := upstreamRequest(ctx, baseURL, protocol, payload, ids, anonymousZenKey)
	if err != nil {
		return g.markExitRetryLater(node)
	}
	resp, err := g.inferenceClient(node.proxy, baseURL, model).Do(req)
	if err != nil {
		if isProxyAuthFailure(err) {
			node.proxy.authFailed.Store(true)
			return exitProbeAuthFailed
		}
		return g.markExitRetryLater(node)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusProxyAuthRequired {
		node.proxy.authFailed.Store(true)
		return exitProbeAuthFailed
	}
	if resp.StatusCode/100 != 2 {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if readErr == nil {
			if isFreeUsageLimitResponse(resp.StatusCode, body) {
				g.anonymous.MarkFreeLimit(node, resp)
				return exitProbeFreeLimit
			}
			if isNetworkAbuseBlock(resp.StatusCode, body) {
				node.proxy.markBlocked(time.Now().Add(g.freeTierBlockTTL()))
				return exitProbeBlocked
			}
			if IsModelUnavailable(resp.StatusCode, string(body)) {
				return exitProbeModelUnavailable
			}
		}
		return g.markExitRetryLater(node)
	}
	if err := consumeProbeResponse(resp, protocol, model); err != nil {
		message := err.Error()
		var failure *wire.StreamFailure
		if errors.As(err, &failure) {
			message = failure.Type + " " + failure.Message
		}
		if IsModelUnavailable(400, message) {
			return exitProbeModelUnavailable
		}
		return g.markExitRetryLater(node)
	}
	if ctx.Err() != nil {
		return g.markExitRetryLater(node)
	}
	return exitProbeOK
}
