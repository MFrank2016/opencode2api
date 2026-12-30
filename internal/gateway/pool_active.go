package gateway

import (
	"net/url"
	"time"

	"opencode2api/internal/config"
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
