package models

import (
	"strings"
	"testing"

	"opencode2api/internal/config"
)

func TestBlockedModelIsHiddenAndRejected(t *testing.T) {
	c := catalogWithModels(map[string]int{
		"minimax-m3.1-flash-free": 200000,
		"other-free":              200000,
	})
	c.SetBlocked([]string{" minimax-m3.1-flash-free ", ""})

	if _, err := c.Route("minimax-m3.1-flash-free", false, false, true); err == nil || !strings.Contains(err.Error(), "models.blocked") {
		t.Fatalf("Route(blocked) error = %v, want a models.blocked rejection", err)
	}
	if _, err := c.RouteForTier("minimax-m3.1-flash-free", config.TierZen, true, false); err == nil {
		t.Fatal("RouteForTier must reject a blocked model")
	}

	routes, snapshot := c.AvailableModels(false, false, true)
	if len(routes) != 1 || routes[0].ID != "other-free" {
		t.Fatalf("AvailableModels = %+v, want only other-free", routes)
	}
	if snapshot.Exposed != 1 {
		t.Fatalf("Exposed = %d, want 1", snapshot.Exposed)
	}

	route, err := c.Route("other-free", false, false, true)
	if err != nil || route.ID != "other-free" {
		t.Fatalf("Route(other-free) = %+v, err = %v", route, err)
	}
}

func TestBlockedAliasTargetIsRejected(t *testing.T) {
	c := catalogWithModels(map[string]int{"minimax-m3.1-flash-free": 200000})
	c.SetBlocked([]string{"minimax-m3.1-flash-free"})
	c.SetAliases(map[string]string{"mini": "minimax-m3.1-flash-free"})

	if _, err := c.Route("mini", false, false, true); err == nil {
		t.Fatal("an alias whose target is blocked must not resolve")
	}
	if !c.Blocked("mini") {
		t.Fatal("Blocked(alias) must report the blocked target")
	}
	if c.Blocked("other-free") {
		t.Fatal("Blocked must not flag an unlisted model")
	}
}

func TestSetBlockedReplacesPreviousList(t *testing.T) {
	c := catalogWithModels(map[string]int{"a-free": 200000, "b-free": 200000})
	c.SetBlocked([]string{"a-free"})
	c.SetBlocked([]string{"b-free"})

	if _, err := c.Route("a-free", false, false, true); err != nil {
		t.Fatalf("a-free should be unblocked after replacement: %v", err)
	}
	if _, err := c.Route("b-free", false, false, true); err == nil {
		t.Fatal("b-free should be blocked after replacement")
	}
}
