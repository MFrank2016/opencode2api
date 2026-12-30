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
