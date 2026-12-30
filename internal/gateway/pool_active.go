package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"opencode2api/internal/config"
	"opencode2api/internal/httpx"
)

const (
	anonymousActivePoolSize          = 3000
	anonymousVerifyConcurrency       = 32
	anonymousVerifyRetryCooldown     = 5 * time.Minute
	anonymousPoolMaintenanceInterval = time.Minute
)

// proxyHostKey identifies the host:port an exit dials so candidates from the
// same decodo port are spread across the sequence instead of exhausting one
// port before moving to the next.
func proxyHostKey(raw string) string {
	clean, _ := config.ParseProxyEntry(raw)
	if u, err := url.Parse(clean); err == nil && u.Host != "" {
		return u.Host
	}
	return clean
}

// interleaveCandidateNodes round-robins nodes grouped by host:port, keeping
// both the first-seen order of groups and the original order inside each.
func interleaveCandidateNodes(nodes []*anonymousNode) []*anonymousNode {
	if len(nodes) == 0 {
		return nil
	}
	order := make([]string, 0)
	groups := make(map[string][]*anonymousNode)
	for _, node := range nodes {
		key := proxyHostKey(node.proxy.name)
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], node)
	}
	pos := make([]int, len(order))
	out := make([]*anonymousNode, 0, len(nodes))
	for len(out) < len(nodes) {
		for i, key := range order {
			group := groups[key]
			if pos[i] >= len(group) {
				continue
			}
			out = append(out, group[pos[i]])
			pos[i]++
		}
	}
	return out
}

func (p *anonymousNodes) addActive(node *anonymousNode) bool {
	if p == nil || node == nil || node.proxy == nil || node.proxy.pool {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if node.blacklisted.Load() || node.inActive.Load() || len(p.active) >= anonymousActivePoolSize {
		return false
	}
	node.inActive.Store(true)
	p.active = append(p.active, node)
	return true
}

func (p *anonymousNodes) nextActive(used []bool) *anonymousNode {
	if p == nil {
		return nil
	}
	now := time.Now().UnixNano()
	p.mu.Lock()
	defer p.mu.Unlock()
	var chosen *anonymousNode
	var least uint64
	for _, node := range p.active {
		if node.index < len(used) && used[node.index] {
			continue
		}
		if node.blacklisted.Load() || node.proxy == nil || !node.proxy.healthy.Load() {
			continue
		}
		if node.proxy.blockedUntil.Load() > now || node.proxy.freeLimitUntil.Load() > now || node.cooldownUntil.Load() > now {
			continue
		}
		if chosen == nil {
			chosen, least = node, node.lastUsed.Load()
			continue
		}
		if used := node.lastUsed.Load(); used < least {
			chosen, least = node, used
		}
	}
	if chosen == nil {
		return nil
	}
	p.useSeq++
	chosen.lastUsed.Store(p.useSeq)
	if chosen.index < len(used) {
		used[chosen.index] = true
	}
	return chosen
}

func (p *anonymousNodes) activeCount() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.active)
}

func (p *anonymousNodes) removeActive(node *anonymousNode) bool {
	if p == nil || node == nil {
		return false
	}
	p.mu.Lock()
	removed := false
	for i, active := range p.active {
		if active == node {
			p.active = append(p.active[:i], p.active[i+1:]...)
			removed = true
			break
		}
	}
	node.inActive.Store(false)
	p.mu.Unlock()
	if removed {
		p.notifyRefill()
	}
	return removed
}

func (p *anonymousNodes) blacklist(node *anonymousNode) {
	if node == nil {
		return
	}
	node.blacklisted.Store(true)
	p.removeActive(node)
}

func (p *anonymousNodes) notifyRefill() {
	if p == nil || p.refill == nil {
		return
	}
	select {
	case p.refill <- struct{}{}:
	default:
	}
}

func isProxyAuthRequired(err error) bool {
	if err == nil {
		return false
	}
	var connectErr *httpx.ProxyConnectError
	if errors.As(err, &connectErr) && connectErr.StatusCode == http.StatusProxyAuthRequired {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "407 Proxy Authentication Required") ||
		strings.Contains(msg, "proxy refused CONNECT: HTTP 407")
}

func (p *anonymousNodes) nextCandidate(now time.Time) *anonymousNode {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.candidates)
	if n == 0 {
		return nil
	}
	nowNs := now.UnixNano()
	start := p.candidatePos % n
	for step := 0; step < n; step++ {
		idx := (start + step) % n
		node := p.candidates[idx]
		if node.inActive.Load() || node.blacklisted.Load() || node.verifyAfter.Load() > nowNs {
			continue
		}
		if node.proxy == nil || !node.proxy.healthy.Load() || node.proxy.blockedUntil.Load() > nowNs || node.proxy.freeLimitUntil.Load() > nowNs || node.cooldownUntil.Load() > nowNs {
			continue
		}
		if !node.verifying.CompareAndSwap(false, true) {
			continue
		}
		p.candidatePos = idx + 1
		return node
	}
	return nil
}

func (p *anonymousNodes) pruneActive(now time.Time) {
	if p == nil {
		return
	}
	nowNs := now.UnixNano()
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := p.active[:0]
	for _, node := range p.active {
		drop := node.blacklisted.Load() || node.proxy == nil || !node.proxy.healthy.Load() ||
			node.proxy.blockedUntil.Load() > nowNs || node.proxy.freeLimitUntil.Load() > nowNs ||
			node.cooldownUntil.Load() > nowNs
		if drop {
			node.inActive.Store(false)
			continue
		}
		kept = append(kept, node)
	}
	for i := len(kept); i < len(p.active); i++ {
		p.active[i] = nil
	}
	p.active = kept
}

func (g *Gateway) probeAnonymousNode(ctx context.Context, node *anonymousNode) error {
	if g == nil || g.anonymous == nil || node == nil {
		return errors.New("anonymous node unavailable")
	}
	if probe := g.anonymous.probe; probe != nil {
		return probe(ctx, node)
	}
	return probeProxyRoute(ctx, node.proxy, proxyHealthCheckURL, proxyHealthCheckTimeout)
}

func (g *Gateway) refillAnonymousPool(ctx context.Context) {
	if g == nil || g.anonymous == nil || ctx.Err() != nil {
		return
	}
	start := time.Now()
	p := g.anonymous
	p.pruneActive(start)
	if p.activeCount() >= anonymousActivePoolSize {
		return
	}
	logger := g.logger
	if logger == nil {
		logger = slog.Default()
	}
	var added, blacklisted atomic.Int32
	var wg sync.WaitGroup
	sem := make(chan struct{}, anonymousVerifyConcurrency)
	scanned := 0
dispatch:
	for scanned < len(p.candidates) && p.activeCount() < anonymousActivePoolSize {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break dispatch
		}
		if ctx.Err() != nil || p.activeCount() >= anonymousActivePoolSize {
			<-sem
			break
		}
		node := p.nextCandidate(time.Now())
		if node == nil {
			<-sem
			break
		}
		scanned++
		wg.Add(1)
		go func(node *anonymousNode) {
			defer wg.Done()
			defer func() { <-sem }()
			defer node.verifying.Store(false)
			err := g.probeAnonymousNode(ctx, node)
			if err == nil {
				if p.addActive(node) {
					added.Add(1)
				}
				return
			}
			if ctx.Err() != nil {
				return
			}
			if isProxyAuthRequired(err) {
				p.blacklist(node)
				blacklisted.Add(1)
				logger.Warn("anonymous proxy rejected CONNECT with 407; blacklisted", "component", "proxy", "event", "anonymous_proxy_blacklisted", "proxy", config.RedactURL(node.proxy.name), "status", http.StatusProxyAuthRequired)
				return
			}
			node.verifyAfter.Store(time.Now().Add(anonymousVerifyRetryCooldown).UnixNano())
		}(node)
	}
	wg.Wait()
	if added.Load() > 0 || blacklisted.Load() > 0 {
		logger.Info("anonymous active proxy pool refilled", "component", "proxy", "event", "anonymous_pool_refill", "active", p.activeCount(), "added", added.Load(), "blacklisted", blacklisted.Load(), "duration_ms", time.Since(start).Milliseconds())
	}
}

// StartAnonymousPoolMaintenance fills and replenishes the verified anonymous
// exit pool right after startup, then every anonymousPoolMaintenanceInterval
// and whenever an eviction notifies refill, until ctx is canceled.
func (g *Gateway) StartAnonymousPoolMaintenance(ctx context.Context) {
	if g == nil || g.anonymous == nil || len(g.anonymous.candidates) == 0 {
		return
	}
	pool := g.anonymous
	go func() {
		g.refillAnonymousPool(ctx)
		ticker := time.NewTicker(anonymousPoolMaintenanceInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				g.refillAnonymousPool(ctx)
			case <-pool.refill:
				g.refillAnonymousPool(ctx)
			}
		}
	}()
}
