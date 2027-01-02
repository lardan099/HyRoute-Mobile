package mobile

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lardan099/hyroute-mobile/internal/hysteria"
	"github.com/lardan099/hyroute-mobile/internal/vless"
	"github.com/xtls/xray-core/app/observatory"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
)

func TestLargeServerGroup(t *testing.T) {
	var servers []hysteria.Profile
	var ids []string
	for i := range 258 {
		id := fmt.Sprintf("server-%d", i)
		ids = append(ids, id)
		servers = append(servers, hysteria.Profile{ID: id, Host: "127.0.0.1", Ports: fmt.Sprint(10000 + i), Auth: "fixture"})
	}
	raw := encodeNetworkTestState(t, clientState{Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: servers}}}})
	for _, invalid := range []string{
		`{"name":"Empty","primary":[],"reserve":"server-0"}`,
		`{"name":"Duplicate","primary":["server-0","server-0"]}`,
		`{"name":"Unknown","primary":["missing"]}`,
	} {
		if _, err := ChangeServerGroup(raw, "", invalid); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
	var state clientState
	var id string
	for _, size := range []int{17, 257} {
		group := serverGroup{Name: "Large", Primary: ids[:size], Reserve: ids[size]}
		def, err := json.Marshal(group)
		if err != nil {
			t.Fatal(err)
		}
		raw, err = ChangeServerGroup(raw, id, string(def))
		if err != nil {
			t.Fatalf("saving %d servers: %v", size, err)
		}
		state, err = decodeClientState(raw)
		if err != nil || len(state.ServerGroups) != 1 {
			t.Fatalf("loading group: %v", err)
		}
		saved := state.ServerGroups[0]
		if !slices.Equal(saved.Primary, group.Primary) || saved.Reserve != group.Reserve {
			t.Fatal("group members changed on save")
		}
		id = saved.ID
	}
	state.Settings.Selected = id
	for _, android := range []bool{false, true} {
		plan, err := NewVPNPlan(encodeNetworkTestState(t, state), android)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := plan.configuration(t.Context(), false, vpnResolveForTest)
		if err != nil || len(cfg.groups) != 1 {
			t.Fatalf("planning large group: %v", err)
		}
		for _, route := range cfg.groups {
			if len(route.primary) != 257 || !strings.HasSuffix(route.fallback, "-reserve") {
				t.Fatal("incomplete group route")
			}
			selector := serverGroupSelector{serverGroupRoute: route}
			report := make([]*observatory.OutboundStatus, len(route.primary))
			for i, tag := range route.primary {
				report[i] = &observatory.OutboundStatus{OutboundTag: tag, Alive: true, Delay: int64(len(report) - i)}
			}
			if got := selector.pickMeasured(report); got != route.primary[256] {
				t.Fatalf("fastest member at end of group was ignored: %s", got)
			}
		}
	}
}

func TestImportedEntryAlsoUsedByStandaloneRule(t *testing.T) {
	auto := hysteria.Profile{ID: "auto", Protocol: hysteria.ProtoVLESS, Balance: &vless.Balance{
		Strategy: "leastLoad", FallbackNode: 2,
	}}
	for i := range 3 {
		auto.Balance.Nodes = append(auto.Balance.Nodes, vless.Node{Host: "127.0.0.1", Port: 8080 + i,
			Settings: vless.Settings{ID: "00000000-0000-4000-8000-000000000003", Flow: vless.FlowVision, Security: "tls"}})
	}
	state := clientState{
		Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: []hysteria.Profile{
			auto, {ID: "exit", Host: "127.0.0.1", Ports: "443", Auth: "fixture"},
		}}}},
		Settings: clientSettings{Selected: "exit", Routing: json.RawMessage(`{"defaultAction":"tunnel","viaProfiles":{"exit":"auto"},"rules":[{"action":"tunnel","domains":["example.test"],"profile":"auto"}]}`)},
	}
	for _, android := range []bool{false, true} {
		plan, err := NewVPNPlan(encodeNetworkTestState(t, state), android)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := plan.configuration(t.Context(), false, vpnResolveForTest)
		if err != nil {
			t.Fatal(err)
		}
		paths := cfg.groups[plan.tags["exit"]+"-balancer"]
		if !cfg.balancers[plan.tags["auto"]+"-balancer"] || cfg.xray["burstObservatory"] == nil ||
			len(paths.primary) != 3 || paths.fallback != paths.primary[1] || len(cfg.hysteriaVision) != 3 {
			t.Fatal("standalone balancer or Hysteria paths lost")
		}
		for _, alias := range cfg.hysteriaVision {
			if strings.HasPrefix(alias, plan.tags["auto"]+"-node-") {
				t.Fatal("chain alias leaked into standalone VLESS selector")
			}
		}
	}
}

func TestServerGroupKeepsUDPOnWorkingEntry(t *testing.T) {
	c := serverGroupSelector{
		serverGroupRoute: serverGroupRoute{primary: []string{"a", "b"}, fallback: "a"},
		ctx:              t.Context(), verifyLive: map[string]bool{}, udpPaths: map[string]*udpPath{},
		statuses: []*observatory.OutboundStatus{
			{OutboundTag: "a", Alive: true, Delay: 10},
			{OutboundTag: "b", Alive: true, Delay: 100},
		},
	}
	first := c.udpPath()
	c.statuses[0].Delay = 300
	second := c.udpPath()
	if first.tag != "a" || second.tag != "b" {
		t.Fatal("new flow did not follow improved latency")
	}
	c.moveFailedUDP()
	select {
	case <-first.failed:
		t.Fatal("latency change interrupted an established flow")
	default:
	}
	c.current = ""
	c.verifyLive["a"] = true
	c.moveFailedUDP()
	select {
	case <-first.failed:
		t.Fatal("interrupted flow without a replacement")
	default:
	}
	c.current = "b"
	c.moveFailedUDP()
	select {
	case <-first.failed:
	default:
		t.Fatal("old flow was not notified when a replacement became available")
	}
	if c.udpPath() != second {
		t.Fatal("healthy replacement was discarded")
	}
}

func TestMainServerGroupChoosesOnFirstFlow(t *testing.T) {
	var queued []string
	for i := range maxConcurrentGroupProbes {
		queued = append(queued, fmt.Sprintf("badStatus-%d", i))
	}
	queued = append(queued, "fast")
	for _, platform := range []string{"iOS", "Android"} {
		t.Run(platform, func(t *testing.T) {
			testCases := []struct {
				name  string
				group serverGroup
				want  string
			}{
				{"FastestPrimary", serverGroup{Primary: []string{"slow", "fast"}, Reserve: "reserve", ToleranceMS: 200}, "fast"},
				{"FailedFirstPrimary", serverGroup{Primary: []string{"failed", "slow"}}, "slow"},
				{"ReserveAfterFailure", serverGroup{Primary: []string{"failed"}, Reserve: "reserve"}, "reserve"},
				{"UnresponsivePrimary", serverGroup{Primary: []string{"unresponsive", "fast"}, Reserve: "reserve"}, "fast"},
				{"BadHTTPStatus", serverGroup{Primary: []string{"badStatus", "slow"}}, "slow"},
				{"OnlyHealthyServerInNextBatch", serverGroup{Primary: queued, Reserve: "reserve"}, "fast"},
			}
			for _, tc := range testCases {
				t.Run(tc.name, func(t *testing.T) {
					testMainServerGroupSelection(t, platform == "Android", tc.group, tc.want)
				})
			}
		})
	}
}

func testMainServerGroupSelection(t *testing.T, android bool, group serverGroup, want string) {
	t.Helper()
	var servers []hysteria.Profile
	addresses := make(map[string]string)
	releaseProbe := make(chan struct{})
	defer close(releaseProbe)
	delays := map[string]time.Duration{"slow": 180 * time.Millisecond, "fast": 80 * time.Millisecond}
	for _, id := range group.memberIDs() {
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/probe" {
				if id == "failed" {
					panic(http.ErrAbortHandler)
				}
				if id == "unresponsive" {
					<-releaseProbe
				}
				if strings.HasPrefix(id, "badStatus") {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				time.Sleep(delays[id])
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = io.WriteString(w, id)
		}))
		t.Cleanup(endpoint.Close)
		addresses[id] = strings.TrimPrefix(endpoint.URL, "http://")
		servers = append(servers, hysteria.Profile{ID: id, Name: id, Host: "127.0.0.1", Ports: "443", Auth: "fixture"})
	}
	group.ID, group.Name = "group", "Group"
	state := clientState{
		Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: servers}}},
		Settings:      clientSettings{Selected: group.ID},
		ServerGroups:  []serverGroup{group},
	}
	plan, err := NewVPNPlan(encodeNetworkTestState(t, state), android)
	if err != nil {
		t.Fatal(err)
	}
	config, err := plan.configuration(t.Context(), false, vpnResolveForTest)
	if err != nil {
		t.Fatal(err)
	}
	if len(config.groups) != 1 {
		t.Fatalf("got %d groups, want 1", len(config.groups))
	}
	for _, route := range config.groups {
		if route.toleranceMS != group.ToleranceMS {
			t.Fatalf("group tolerance lost: got %d, want %d", route.toleranceMS, group.ToleranceMS)
		}
	}
	for _, raw := range config.xray["outbounds"].([]any) {
		out := raw.(map[string]any)
		label := strings.TrimSuffix(config.labels[out["tag"].(string)], " (резерв)")
		if address := addresses[strings.TrimPrefix(label, "Group · ")]; address != "" {
			// Keep the production group tags and routing, with local outbounds
			// so the fixture controls the delay of each path independently.
			out["protocol"] = "freedom"
			out["settings"] = map[string]any{
				"redirect":   address,
				"finalRules": []any{map[string]any{"action": "allow", "ip": []string{"127.0.0.1/32"}}},
			}
			delete(out, "streamSettings")
		}
	}
	config.groupProbeURL = "http://127.0.0.1:1/probe"
	instance, err := config.start(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = instance.Close() })
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			dest, err := xnet.ParseDestination("tcp:" + address)
			if err != nil {
				return nil, err
			}
			ctx = session.ContextWithInbound(ctx, &session.Inbound{Tag: "hyroute-tun"})
			return core.Dial(ctx, instance, dest)
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 1500 * time.Millisecond}
	res, err := client.Get("http://127.0.0.1:1/traffic")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != want {
		t.Fatalf("first flow used %q, want %q", body, want)
	}
}

func TestServerGroupCustomTolerance(t *testing.T) {
	for _, threshold := range []int64{10, 25, 1000} {
		c := serverGroupSelector{serverGroupRoute: serverGroupRoute{primary: []string{"a", "b"}, toleranceMS: threshold}}
		a := &observatory.OutboundStatus{OutboundTag: "a", Alive: true, Delay: 100 + threshold}
		b := &observatory.OutboundStatus{OutboundTag: "b", Alive: true, Delay: 100}
		c.current = "a"
		report := []*observatory.OutboundStatus{a, b}
		if c.pickMeasured(report) != "a" {
			t.Fatalf("switched at exactly %d ms", threshold)
		}
		a.Delay++
		if c.pickMeasured(report) != "b" {
			t.Fatalf("did not switch above %d ms", threshold)
		}
		b.Alive = false
		if c.pickMeasured(report) != "a" {
			t.Fatalf("failed node retained with tolerance %d", threshold)
		}
	}
}

func TestServerGroupKeepsItsHealthyNodeUntilThereIsAClearImprovement(t *testing.T) {
	selector := serverGroupSelector{serverGroupRoute: serverGroupRoute{primary: []string{"a", "b"}}}
	for _, sample := range []struct {
		a, b int64
		want string
	}{
		{100, 130, "a"},
		{115, 90, "a"},
		{145, 95, "a"},
		{146, 95, "b"},
		{82, 97, "b"},
	} {
		report := []*observatory.OutboundStatus{
			{OutboundTag: "a", Alive: true, Delay: sample.a},
			{OutboundTag: "b", Alive: true, Delay: sample.b},
			{OutboundTag: "reserve", Alive: true, Delay: 1},
		}
		if got := selector.pickMeasured(report); got != sample.want {
			t.Fatalf("with sample %+v selected %q", sample, got)
		}
	}
	if got := selector.pickMeasured([]*observatory.OutboundStatus{
		{OutboundTag: "a", Alive: true, Delay: 150},
		{OutboundTag: "b", Alive: false},
	}); got != "a" {
		t.Fatalf("failed active node should switch immediately, selected %q", got)
	}
}
