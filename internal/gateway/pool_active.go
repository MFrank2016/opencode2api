package gateway

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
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
