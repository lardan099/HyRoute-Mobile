package mobile

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lardan099/hyroute-mobile/internal/hysteria"
	"github.com/xtls/xray-core/app/observatory"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
)

func TestMainServerGroupChoosesOnFirstFlow(t *testing.T) {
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
	for _, member := range []struct {
		id    string
		delay time.Duration
	}{{"slow", 180 * time.Millisecond}, {"fast", 80 * time.Millisecond}, {"reserve", 0}, {"failed", 0}, {"unresponsive", 0}, {"badStatus", 0}} {
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/probe" {
				if member.id == "failed" {
					panic(http.ErrAbortHandler)
				}
				if member.id == "unresponsive" {
					<-releaseProbe
				}
				if member.id == "badStatus" {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				time.Sleep(member.delay)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = io.WriteString(w, member.id)
		}))
		t.Cleanup(endpoint.Close)
		addresses[member.id] = strings.TrimPrefix(endpoint.URL, "http://")
		servers = append(servers, hysteria.Profile{ID: member.id, Name: member.id, Host: "127.0.0.1", Ports: "443", Auth: "fixture"})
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
