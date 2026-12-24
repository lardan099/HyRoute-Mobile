package mobile

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestChainHealthTracksOnlyActiveChainsAndPreservesRetryAcrossRestart(t *testing.T) {
	out := func(tag string, conn string) any {
		return map[string]any{"tag": tag, "streamSettings": map[string]any{"sockopt": map[string]any{"dialerProxy": conn}}}
	}
	health := newChainHealth([]any{out("first", "vless"), out("second", "vless"), out("direct", "")})
	if finish, _ := health.use("direct"); health.next() != "" || finish != nil {
		t.Fatal("idle VPN and direct traffic should not start checks")
	}
	finish, _ := health.use("first")
	if got := health.next(); got != "first" {
		t.Fatalf("active chain = %q", got)
	}
	if health.result("first", false, 0) != "failed" || health.result("first", true, 0) != "healthy" ||
		health.result("first", false, 0) != "failed" {
		t.Fatal("a successful check must reset the failure streak")
	}
	finishSecond, _ := health.use("second")
	defer finishSecond()
	if health.next() != "first" || health.result("first", false, 0) != "restart" {
		t.Fatal("a second consecutive failure must apply to the same chain")
	}
	health.restart()
	finish()
	if health.tags["first"].active != 0 || health.next() != "first" {
		t.Fatal("restart must retain the affected chain without counting the old flow")
	}
	if health.result("first", false, 0) != "failed" || health.result("first", true, 0) != "healthy" ||
		health.next() != "second" {
		t.Fatal("recovery must reset the failure streak and continue checking other routes")
	}
}

func TestChainHealthSkipsExpiredTrafficAndCancelledSession(t *testing.T) {
	health := &chainHealth{tags: map[string]*chainActivity{
		"old": {lastUsed: time.Now().Add(-2 * chainRecentTraffic)},
	}}
	if health.next() != "" {
		t.Fatal("expired traffic must not trigger checks")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	session := &VPNSession{ctx: ctx, health: health}
	if got := session.CheckChains(); got != "idle" {
		t.Fatalf("cancelled session returned %q", got)
	}
}

func TestChainHealthReleasesFailedRouteAfterTrafficExpires(t *testing.T) {
	health := &chainHealth{tags: map[string]*chainActivity{
		"old":  {responses: new(atomic.Uint64)},
		"live": {responses: new(atomic.Uint64)},
	}}
	finish, _ := health.use("old")
	health.result("old", false, 0)
	health.result("old", false, 0)
	health.restart()
	finish()
	health.tags["old"].lastUsed = time.Now().Add(-2 * chainRecentTraffic)
	stop, _ := health.use("live")
	defer stop()
	if got := health.next(); got != "live" {
		t.Fatalf("expired retry starved the active route: %q", got)
	}
	if health.current != "" || health.failures != 0 {
		t.Fatal("expired retry retained its failure streak")
	}
}

func TestChainHealthRecognizesTrafficBetweenFailedChecks(t *testing.T) {
	health := &chainHealth{tags: map[string]*chainActivity{
		"chain": {responses: new(atomic.Uint64)},
	}}
	finish, responses := health.use("chain")
	defer finish()
	health.result("chain", false, 0)
	responses.Add(1)
	if got := health.result("chain", false, responses.Load()); got != "healthy" {
		t.Fatalf("response between probes left the chain in recovery: %s", got)
	}
}
