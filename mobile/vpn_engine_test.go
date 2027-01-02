package mobile

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lardan099/hyroute-mobile/internal/hysteria"
	"github.com/lardan099/hyroute-mobile/internal/vless"
	"github.com/xtls/reality"
	xctx "github.com/xtls/xray-core/common/ctx"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	_ "github.com/xtls/xray-core/proxy/vless/inbound"
)

func TestVPNRoutesThroughEmbeddedVLESSBalance(t *testing.T) {
	const credential = "00000000-0000-4000-8000-000000000001"
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("hyroute-vpn-test"))
	}))
	defer endpoint.Close()
	socket, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := socket.Addr().(*net.TCPAddr).Port
	_ = socket.Close()
	serverConfig := fmt.Sprintf(`{"log":{"loglevel":"none","access":"none"},
		"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"vless",
		  "settings":{"decryption":"none","clients":[{"id":%q}]}}],
		"outbounds":[{"protocol":"freedom","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}]}`, port, credential)
	startVPNTestServer(t, serverConfig)
	assertVPNRoundTrip(t, hysteria.Profile{ID: "auto", Name: "Auto", Protocol: hysteria.ProtoVLESS,
		Balance: &vless.Balance{Strategy: "leastPing", FallbackNode: 1, BlockBitTorrent: true, Nodes: []vless.Node{{
			Host: "127.0.0.1", Port: port, Settings: vless.Settings{ID: credential},
		}}}}, endpoint.URL)
	state := clientState{Subscriptions: []savedSubscription{{URL: "https://example.test/secret", Snapshot: importedSubscription{
		Servers: []hysteria.Profile{
			{ID: "primary", Host: "primary.invalid", Ports: "443", Auth: "unresolved"},
			{ID: "reserve", Host: "127.0.0.1", Ports: fmt.Sprint(port), Protocol: hysteria.ProtoVLESS, VLESS: vless.Settings{ID: credential}},
		},
	}}}}
	raw := encodeNetworkTestState(t, state)
	for _, invalid := range []int{9, 1001, -1} {
		if _, err := ChangeServerGroup(raw, "", fmt.Sprintf(`{"name":"Group","primary":["primary"],"toleranceMs":%d}`, invalid)); err == nil {
			t.Fatalf("accepted invalid tolerance %d", invalid)
		}
	}
	updated, err := ChangeServerGroup(raw, "", `{"name":"Group","primary":["primary"],"reserve":"reserve","toleranceMs":120}`)
	if err != nil {
		t.Fatal(err)
	}
	state, err = decodeClientState(updated)
	if err != nil {
		t.Fatal(err)
	}
	state.Settings.Selected = state.ServerGroups[0].ID
	raw = encodeNetworkTestState(t, state)
	if _, err := ChangeServerGroup(raw, state.Settings.Selected, ""); err == nil {
		t.Fatal("selected group was deleted")
	}
	recovery, err := VPNRecoveryState(raw)
	if err != nil || strings.Contains(recovery, "example.test/secret") {
		t.Fatalf("recovery must omit subscription URL: %v", err)
	}
	recovered, err := decodeClientState(recovery)
	if err != nil || len(recovered.ServerGroups) != 1 || recovered.ServerGroups[0].ToleranceMS != 120 {
		t.Fatal("group tolerance lost during recovery")
	}
	assertVPNStateRoundTrip(t, recovery, endpoint.URL)

	groupID := state.Settings.Selected
	noReserve, err := ChangeServerGroup(raw, groupID, `{"name":"Group without reserve","primary":["reserve"]}`)
	if err != nil {
		t.Fatal(err)
	}
	assertVPNStateRoundTrip(t, noReserve, endpoint.URL)
}

func TestIOSVPNPlanUsesDisplayedProfileAfterSelectedServerDisappears(t *testing.T) {
	const credential = "00000000-0000-4000-8000-000000000001"
	servers := []hysteria.Profile{
		{ID: "gone", Missing: true},
		{ID: "regular", Host: "127.0.0.1", Ports: "443", Auth: "fixture"},
		{ID: "auto", Protocol: hysteria.ProtoVLESS, Balance: &vless.Balance{Nodes: []vless.Node{{
			Host: "127.0.0.1", Port: 443, Settings: vless.Settings{ID: credential},
		}}}},
	}
	state := clientState{Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: servers}}},
		Settings: clientSettings{Selected: "gone"}}
	check := func(wantProfile, wantIssue string) {
		t.Helper()
		data, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		result := InspectIOSVPNPlan(string(data))
		if result.Issue() != wantIssue {
			t.Fatalf("issue = %q, want %q", result.Issue(), wantIssue)
		}
		if wantProfile != "" && (result.Plan() == nil || result.Plan().selected != wantProfile) {
			t.Fatalf("expected selected profile %q", wantProfile)
		}
	}
	check("auto", "")
	state.Settings.Selected = "regular"
	check("regular", "")
	state.Settings.Routing = json.RawMessage(`{"rules":[{"action":"tunnel","domains":["example.test"],"profile":"gone"}]}`)
	check("", "reference")
	state.Settings.Routing = nil
	state.Subscriptions = nil
	check("", "profile")
}

func TestIOSChainRepairWithExistingUnavailableGeoRules(t *testing.T) {
	ConfigureGeo(t.TempDir())
	state := `{"subscriptions":[{"snapshot":{"servers":[{"id":"active","host":"127.0.0.1","ports":"443","auth":"fixture"}]} }],
		"settings":{"selected":"active","routing":{"defaultAction":"tunnel",
		"rules":[{"action":"direct","domains":["geosite:youtube"]}],"viaProfiles":{"active":"gone"}}}}`
	settings := `{"selected":"active","routing":{"defaultAction":"tunnel",
		"rules":[{"action":"direct","domains":["geosite:youtube"]}]}}`
	updated, err := SaveClientSettings(state, settings, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(updated, "gone") {
		t.Fatal("the unavailable link survived explicit removal")
	}
	if issue := InspectIOSVPNPlan(updated).Issue(); issue != "geo" {
		t.Fatalf("starting the VPN must still require geodata, issue = %q", issue)
	}
	changedRules := strings.Replace(settings, "geosite:youtube", "geosite:telegram", 1)
	if _, err := SaveClientSettings(state, changedRules, false); err == nil {
		t.Fatal("a changed rule referencing missing data must still be rejected")
	}

	twoMissing := strings.Replace(updated, `"geosite:youtube"`, `"geosite:youtube","geoip:telegram","geoip:private"`, 1)
	result := InspectIOSVPNPlan(twoMissing)
	if result.Issue() != "geo" || result.GeoCategories() != `["geosite:youtube","geoip:telegram"]` {
		t.Fatalf("geo diagnosis = %q, %q", result.Issue(), result.GeoCategories())
	}
	oneMissing := strings.Replace(settings, `"geosite:youtube"`, `"geoip:telegram","geoip:private"`, 1)
	repaired, err := SaveClientSettings(twoMissing, oneMissing, false)
	if err != nil {
		t.Fatal(err)
	}
	if issue := InspectIOSVPNPlan(repaired).Issue(); issue != "geo" {
		t.Fatalf("remaining unavailable category must still block startup, issue = %q", issue)
	}
	if _, err := SaveClientSettings(twoMissing, changedRules, false); err == nil {
		t.Fatal("a partial repair cannot introduce a new unavailable category")
	}
	repaired, err = SaveClientSettings(repaired, strings.Replace(oneMissing, `"geoip:telegram",`, "", 1), false)
	if err != nil {
		t.Fatal(err)
	}
	if issue := InspectIOSVPNPlan(repaired).Issue(); issue != "" {
		t.Fatalf("repaired routing must allow startup, issue = %q", issue)
	}
}

func TestIOSRejectsCycleThroughGroupMember(t *testing.T) {
	raw := `{"subscriptions":[{"snapshot":{"servers":[
		{"id":"moscow","name":"Москва","host":"192.0.2.1","ports":"443","auth":"local"},
		{"id":"other","name":"Запасной","host":"192.0.2.2","ports":"443","auth":"local"}]}}],
		"settings":{"selected":"moscow"},
		"serverGroups":[{"id":"entry","name":"Вход","primary":["moscow"],"reserve":"other"}]}`
	settings := `{"selected":"moscow","routing":{"defaultAction":"tunnel","viaProfiles":{"moscow":"entry"}}}`
	if _, err := SaveClientSettings(raw, settings, false); err == nil ||
		!strings.Contains(err.Error(), "Цепочка замыкается") ||
		!strings.Contains(err.Error(), "Москва") || !strings.Contains(err.Error(), "Вход") {
		t.Fatalf("wanted specific cycle through a group member, got %v", err)
	}
}

func TestHysteriaMaskFromLink(t *testing.T) {
	for _, test := range []struct{ query, size string }{
		{"obfs=salamander&obfs-password=test-mask", ""},
		{"obfs=gecko&obfs-password=test-mask", "512-1200"},
		{`fm={"udp":[{"type":"salamander","settings":{"packetSize":"600-1100","password":"test-mask"}}]}`, "600-1100"},
	} {
		profile, _, err := hysteria.ParseURI("hy2://test@127.0.0.1:443?" + test.query)
		if err != nil {
			t.Fatal(err)
		}
		out, err := profileOutbound(profile, netip.MustParseAddr("127.0.0.1"), "test")
		if err != nil {
			t.Fatal(err)
		}
		stream := out["streamSettings"].(map[string]any)
		finalMask := stream["finalmask"].(map[string]any)
		quic := finalMask["quicParams"].(map[string]any)
		if quic["disableChromeParrot"] != true || quic["disablePathMTUDiscovery"] != true {
			t.Fatalf("unexpected mobile QUIC configuration for %s", test.query)
		}
		mask := finalMask["udp"].([]any)[0].(map[string]any)
		settings := mask["settings"].(map[string]any)
		size, present := settings["packetSize"]
		if mask["type"] != "salamander" || settings["password"] != "test-mask" ||
			present != (test.size != "") || present && size != test.size {
			t.Fatalf("unexpected mask for %s", test.query)
		}
	}
}

func TestVPNRoutesThroughEmbeddedHysteria(t *testing.T) {
	const auth = "local-hysteria-test"
	response := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("hyroute-vpn-test"))
	})
	endpoint := httptest.NewServer(response)
	defer endpoint.Close()
	tlsFixture := httptest.NewTLSServer(response)
	defer tlsFixture.Close()
	cert := tlsFixture.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	startServer := func(t *testing.T, mask string, redirect ...string) int {
		t.Helper()
		socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := socket.LocalAddr().(*net.UDPAddr).Port
		_ = socket.Close()
		serverConfig := fmt.Sprintf(`{"log":{"loglevel":"none","access":"none"},
		"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"hysteria",
		  "settings":{"version":2,"clients":[{"auth":%q}]},
		  "streamSettings":{"network":"hysteria","security":"tls","hysteriaSettings":{"version":2},
		  "finalmask":{"udp":[%s]},"tlsSettings":{"alpn":["h3"],"certificates":[{"certificate":[%q],"key":[%q]}]}}}],
		"outbounds":[{"protocol":"freedom","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}]}`,
			port, auth, mask, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
		if len(redirect) != 0 {
			serverConfig = strings.Replace(serverConfig, `"finalRules"`, fmt.Sprintf(`"redirect":%q,"finalRules"`, redirect[0]), 1)
		}
		startVPNTestServer(t, serverConfig)
		return port
	}
	port := startServer(t, "")
	exit := hysteria.Profile{ID: "hy2", Name: "Hysteria test", Host: "127.0.0.1",
		Ports: fmt.Sprint(port), Auth: auth, TLS: hysteria.TLS{PinSHA256: fmt.Sprintf("%x", sha256.Sum256(cert.Certificate[0]))},
	}
	t.Run("Single", func(t *testing.T) { assertVPNRoundTrip(t, exit, endpoint.URL) })
	t.Run("MaskedPortRange", func(t *testing.T) {
		for _, mode := range []string{"gecko", "salamander"} {
			t.Run(mode, func(t *testing.T) {
				settings := `"password":"test-mask"`
				if mode == "gecko" {
					settings += `,"packetSize":"512-1200"`
				}
				port := startServer(t, `{"type":"salamander","settings":{`+settings+`}}`)
				dest := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
				a, _ := stallableUDPRelay(t, dest, 0)
				b, _ := stallableUDPRelay(t, dest, 0)
				link := fmt.Sprintf("hy2://%s@127.0.0.1:%d?mport=%d,%d&mportHopInt=5&obfs=%s&obfs-password=test-mask&pinSHA256=%s#Test", auth, a.Port(), a.Port(), b.Port(), mode, exit.TLS.PinSHA256)
				raw, err := AddClientSubscription("", link, false)
				if err != nil {
					t.Fatal(err)
				}
				assertVPNStateRoundTrip(t, raw, endpoint.URL)
			})
		}
	})
	t.Run("GeckoPortRecovery", func(t *testing.T) {
		port := startServer(t, `{"type":"salamander","settings":{"password":"test-mask","packetSize":"512-1200"}}`)
		server := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
		for _, scenario := range []string{"SilentNext", "SilentInitial", "Switch"} {
			t.Run(scenario, func(t *testing.T) {
				testGeckoPortRecovery(t, server, exit, endpoint.URL, scenario, nil)
			})
			t.Run("Reality/"+scenario, func(t *testing.T) {
				entry := startRealityEntry(t, tlsFixture.Listener.Addr().String(), 0, vless.FlowVision)
				testGeckoPortRecovery(t, server, exit, endpoint.URL, scenario, &entry)
			})
		}
	})
	t.Run("GeckoDatagrams", func(t *testing.T) {
		for _, android := range []bool{false, true} {
			t.Run(fmt.Sprintf("android=%v", android), func(t *testing.T) {
				port := startServer(t, `{"type":"salamander","settings":{"password":"test-mask","packetSize":"512-1200"}}`, startUDPEcho(t))
				relay, _ := stallableUDPRelay(t, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)), 1232)
				raw, err := AddClientSubscription("", fmt.Sprintf("hy2://%s@127.0.0.1:%d?obfs=gecko&obfs-password=test-mask&pinSHA256=%s#UDP", auth, relay.Port(), exit.TLS.PinSHA256), false)
				if err != nil {
					t.Fatal(err)
				}
				assertGeckoDatagrams(t, raw, android)
			})
		}
	})
	t.Run("LiveSwitchGecko", func(t *testing.T) {
		second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("gecko"))
		}))
		defer second.Close()
		gecko := exit
		gecko.ID, gecko.Name = "gecko", "Gecko live"
		gecko.Obfs = hysteria.Obfs{Type: "gecko", Password: "test-mask"}
		gecko.Ports = fmt.Sprint(startServer(t, `{"type":"salamander","settings":{"password":"test-mask","packetSize":"512-1200"}}`, second.Listener.Addr().String()))
		for _, android := range []bool{false, true} {
			t.Run(fmt.Sprintf("android=%v", android), func(t *testing.T) {
				testLiveSwitch(t, android, exit, gecko, endpoint.URL)
			})
		}
	})
	t.Run("Gecko", func(t *testing.T) {
		geckoPort := startServer(t, `{"type":"salamander","settings":{"password":"test-mask","packetSize":"512-1200"}}`)
		// 1280-byte path MTU minus IPv6 and UDP headers. A small request
		// can succeed even when every full-size data packet is dropped.
		relay, _ := stallableUDPRelay(t, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(geckoPort)), 1232)
		raw, err := AddClientSubscription("", fmt.Sprintf("hy2://%s@127.0.0.1:%d?obfs=gecko&obfs-password=test-mask&pinSHA256=%s#Test", auth, relay.Port(), exit.TLS.PinSHA256), false)
		if err != nil {
			t.Fatal(err)
		}
		assertVPNStateRoundTrip(t, raw, endpoint.URL+"/"+strings.Repeat("a", 4096))
		t.Run("Diagnostic", func(t *testing.T) { testGeckoDiagnostic(t, raw) })
		badPin := exit
		badPin.Ports = fmt.Sprint(relay.Port())
		badPin.Obfs = hysteria.Obfs{Type: "gecko", Password: "test-mask"}
		badPin.TLS.PinSHA256 = strings.Repeat("01", 32)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if status, _ := (probeTarget{profile: badPin}).measure(ctx, endpoint.URL, nil); status != "certificate" {
			t.Fatalf("Gecko probe with incorrect certificate pin returned %q", status)
		}
	})
	t.Run("RealityToGecko", func(t *testing.T) {
		for _, network := range []string{"tcp", "udp"} {
			t.Run(network, func(t *testing.T) {
				target := endpoint.Listener.Addr().String()
				if network == "udp" {
					target = startUDPEcho(t)
				}
				port := startServer(t, `{"type":"salamander","settings":{"password":"test-mask","packetSize":"512-1200"}}`, target)
				// Only the VLESS entry knows the Gecko port. Only the exit knows the TCP/UDP target.
				for _, flow := range []string{"", vless.FlowVision} {
					entry := startRealityEntry(t, tlsFixture.Listener.Addr().String(), port, flow)
					via := exit
					via.Ports = "443"
					via.Obfs = hysteria.Obfs{Type: "gecko", Password: "test-mask"}
					state := clientState{
						Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: []hysteria.Profile{entry, via}}}},
						Settings:      clientSettings{Selected: via.ID, Routing: json.RawMessage(`{"defaultAction":"tunnel","viaProfiles":{"hy2":"reality"}}`)},
					}
					raw := encodeNetworkTestState(t, state)
					for _, android := range []bool{false, true} {
						t.Run(fmt.Sprintf("vision=%v/android=%v", flow != "", android), func(t *testing.T) {
							if network == "udp" {
								assertGeckoDatagrams(t, raw, android)
							} else {
								assertVPNStateRoundTripWithLog(t, raw, "http://127.0.0.1:1/"+strings.Repeat("a", 4096), android, nil)
							}
						})
					}
				}
			})
		}
	})
	for _, mode := range []string{"Media", "MediaHandshake", "MediaAndroid", "MediaChapter", "MediaProbe", "MediaBusy", "MediaAuto"} {
		t.Run(mode, func(t *testing.T) {
			via := exit
			via.Ports = "443"
			via.Obfs = hysteria.Obfs{Type: "gecko", Password: "test-mask"}
			port := startServer(t, `{"type":"salamander","settings":{"password":"test-mask","packetSize":"512-1200"}}`)
			relay, stall := stallableUDPRelay(t, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)), 0)
			entry := startRealityEntry(t, tlsFixture.Listener.Addr().String(), int(relay.Port()), vless.FlowVision)
			other := startRealityEntry(t, tlsFixture.Listener.Addr().String(), port, vless.FlowVision)
			other.ID, other.Name = "other", "Backup"
			state := clientState{
				Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: []hysteria.Profile{entry, other, via}}}},
				Settings:      clientSettings{Selected: via.ID, Routing: json.RawMessage(`{"defaultAction":"tunnel","viaProfiles":{"hy2":"entry"}}`)},
				ServerGroups:  []serverGroup{{ID: "entry", Name: "Entry", Primary: []string{entry.ID}, Reserve: other.ID}},
			}
			if mode == "MediaAuto" {
				blackhole, _ := stallableUDPRelay(t, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)), 1)
				silent := startRealityEntry(t, tlsFixture.Listener.Addr().String(), int(blackhole.Port()), vless.FlowVision)
				auto := hysteria.Profile{ID: "entry", Name: "Auto", Protocol: hysteria.ProtoVLESS,
					Balance: &vless.Balance{Strategy: "leastPing", FallbackNode: 1}}
				for _, node := range []hysteria.Profile{silent, other} {
					var number int
					if _, err := fmt.Sscan(node.Ports, &number); err != nil {
						t.Fatal(err)
					}
					auto.Balance.Nodes = append(auto.Balance.Nodes, vless.Node{Host: node.Host, Port: number, Settings: node.VLESS})
				}
				state.ServerGroups = nil
				state.Subscriptions[0].Snapshot.Servers = []hysteria.Profile{auto, via}
			}
			if mode == "MediaBusy" {
				// Keep the initial scan busy longer than the media client's
				// deadline. The reserve must still be ready for a live failure.
				blackhole, _ := stallableUDPRelay(t, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)), 1)
				silent := startRealityEntry(t, tlsFixture.Listener.Addr().String(), int(blackhole.Port()), vless.FlowVision)
				for i := range maxConcurrentGroupProbes + 1 {
					silent.ID = fmt.Sprintf("silent-%d", i)
					state.Subscriptions[0].Snapshot.Servers = append(state.Subscriptions[0].Snapshot.Servers, silent)
					state.ServerGroups[0].Primary = append(state.ServerGroups[0].Primary, silent.ID)
				}
			}
			if mode == "MediaProbe" {
				testChainMeasurement(t, state)
				return
			}
			testChainMedia(t, encodeNetworkTestState(t, state), stall, mode)
		})
	}
	t.Run("GroupToGecko", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			android, silent bool
		}{{"iOS", false, false}, {"Android", true, false}, {"SilentUDP", false, true}} {
			t.Run(tc.name, func(t *testing.T) {
				android := tc.android
				// Only the entries know the ports of the local Gecko listeners.
				// Each uses the same exit credentials and a distinct test origin
				// to make the actual entry observable in the response.
				via := exit
				via.Ports = "443"
				via.Obfs = hysteria.Obfs{Type: "gecko", Password: "test-mask"}
				servers := []hysteria.Profile{via}
				var probes [3]atomic.Int32
				var fast *httptest.Server
				var stallFast func()
				var down atomic.Bool
				for i, name := range []string{"slow", "fast", "reserve"} {
					origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/probe" {
							probes[i].Add(1)
							if i == 0 {
								time.Sleep(150 * time.Millisecond)
								if down.Load() {
									w.WriteHeader(503)
									return
								}
							}
							w.WriteHeader(204)
							return
						}
						_, _ = io.WriteString(w, name)
					}))
					t.Cleanup(origin.Close)
					if i == 1 {
						fast = origin
					}
					port := startServer(t, `{"type":"salamander","settings":{"password":"test-mask","packetSize":"512-1200"}}`, origin.Listener.Addr().String())
					if i == 1 {
						relay, stall := stallableUDPRelay(t, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)), 0)
						port, stallFast = int(relay.Port()), stall
					}
					entry := startRealityEntry(t, tlsFixture.Listener.Addr().String(), port, vless.FlowVision)
					entry.ID, entry.Name = name, name
					servers = append(servers, entry)
				}
				state := clientState{
					Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: servers}}},
					Settings:      clientSettings{Selected: via.ID, Routing: json.RawMessage(`{"defaultAction":"tunnel","viaProfiles":{"hy2":"entry"}}`)},
					ServerGroups:  []serverGroup{{ID: "entry", Name: "Entry", Primary: []string{"slow", "fast"}, Reserve: "reserve", ToleranceMS: 500}},
				}
				plan, err := NewVPNPlan(encodeNetworkTestState(t, state), android)
				if err != nil {
					t.Fatal(err)
				}
				cfg, err := plan.configuration(t.Context(), false, vpnResolveForTest)
				if err != nil {
					t.Fatal(err)
				}
				cfg.groupProbeURL = "http://127.0.0.1:1/probe"
				instance, err := cfg.start(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer instance.Close()
				transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
					dest, err := xnet.ParseDestination("tcp:" + addr)
					if err != nil {
						return nil, err
					}
					ctx = xctx.ContextWithID(ctx, 35)
					return core.Dial(session.ContextWithInbound(ctx, &session.Inbound{Tag: "hyroute-tun"}), instance, dest)
				}}
				defer transport.CloseIdleConnections()
				client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
				// Stop the socket used by the initial measurement. User traffic
				// must open its own session on the winning route.
				deadline := time.Now().Add(3 * time.Second)
				for probes[1].Load() == 0 && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if probes[1].Load() == 0 {
					t.Fatal("no initial probe through the fast entry")
				}
				time.Sleep(50 * time.Millisecond)
				if !tc.silent {
					stallFast()
				}
				get := func() string {
					resp, err := client.Get("http://127.0.0.1:1/traffic")
					if err != nil {
						return err.Error()
					}
					defer resp.Body.Close()
					body, _ := io.ReadAll(resp.Body)
					return string(body)
				}
				if got := get(); got != "fast" {
					t.Fatalf("first entry = %q", got)
				}
				for i := range probes {
					if probes[i].Load() == 0 {
						t.Fatalf("missing full probe via entry %d", i)
					}
				}
				if !android && (len(cfg.health.tags) != 1 || cfg.health.tags[plan.tags[via.ID]] == nil) {
					t.Fatal("health check must track the logical exit")
				}
				await := func(want string, limit time.Duration) {
					t.Helper()
					start := time.Now()
					for {
						got := get()
						if got == want {
							t.Logf("selected %s after %s", want, time.Since(start))
							return
						}
						if time.Since(start) > limit {
							t.Fatalf("wanted %s, got %q; probes %d %d %d", want, got, probes[0].Load(), probes[1].Load(), probes[2].Load())
						}
						time.Sleep(100 * time.Millisecond)
					}
				}
				if tc.silent {
					// No error is delivered by the relay. The active path check
					// must notice the loss even without a new user request.
					stallFast()
					time.Sleep(chainRecheckInterval + groupProbeTimeout + time.Second)
					if got := get(); got != "slow" {
						t.Fatalf("silent UDP stall retained the broken route: %s", got)
					}
					return
				}
				fast.Close()
				if got := get(); got == "fast" {
					t.Fatal("closed origin served traffic")
				}
				await("slow", 5*time.Second)
				down.Store(true)
				await("reserve", 13*time.Second)
				down.Store(false)
				await("slow", 7*time.Second)
			})
		}
	})
	t.Run("ViaVisionUDP443", func(t *testing.T) {
		const credential = "00000000-0000-4000-8000-000000000003"
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		entryPort := listener.Addr().(*net.TCPAddr).Port
		_ = listener.Close()
		startVPNTestServer(t, fmt.Sprintf(`{"log":{"loglevel":"none","access":"none"},
			"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"vless",
			  "settings":{"decryption":"none","clients":[{"id":%q,"flow":"xtls-rprx-vision"}]},
			  "streamSettings":{"security":"tls","tlsSettings":{"certificates":[{"certificate":[%q],"key":[%q]}]}}}],
			"outbounds":[{"protocol":"freedom","settings":{"redirect":"127.0.0.1:%d",
			  "finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}]}`,
			entryPort, credential, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), port))
		vision := hysteria.Profile{
			ID: "vision", Name: "Vision entry", Protocol: hysteria.ProtoVLESS, Host: "127.0.0.1", Ports: fmt.Sprint(entryPort),
			VLESS: vless.Settings{ID: credential, Flow: vless.FlowVision, Security: "tls", PinSHA256: exit.TLS.PinSHA256},
		}
		for _, entry := range []string{"vision", "group"} {
			t.Run(entry, func(t *testing.T) {
				via := exit
				// The entry forwards UDP/443 to the unprivileged local Hysteria port.
				via.Ports = "443"
				state := clientState{
					Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: []hysteria.Profile{via, vision}}}},
					Settings: clientSettings{
						Selected: via.ID,
						Routing:  json.RawMessage(fmt.Sprintf(`{"defaultAction":"tunnel","viaProfiles":{"hy2":%q}}`, entry)),
					},
					ServerGroups: []serverGroup{{ID: "group", Name: "Vision group", Primary: []string{vision.ID}}},
				}
				assertVPNStateRoundTrip(t, encodeNetworkTestState(t, state), endpoint.URL)
			})
		}
	})
	t.Run("ViaGroupReserve", func(t *testing.T) {
		const credential = "00000000-0000-4000-8000-000000000002"
		upstream, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		entryPort := upstream.Addr().(*net.TCPAddr).Port
		_ = upstream.Close()
		startVPNTestServer(t, fmt.Sprintf(`{"log":{"loglevel":"none","access":"none"},
			"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"vless",
			  "settings":{"decryption":"none","clients":[{"id":%q}]}}],
			"outbounds":[{"protocol":"freedom","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}]}`,
			entryPort, credential))
		state := clientState{
			Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: []hysteria.Profile{
				exit, {ID: "primary", Host: "primary.invalid", Ports: "443", Auth: "unresolved"},
				{ID: "auto", Name: "Imported Auto", Protocol: hysteria.ProtoVLESS, Balance: &vless.Balance{
					FallbackNode: 1, Strategy: "leastPing", Nodes: []vless.Node{{
						Host: "127.0.0.1", Port: entryPort, Settings: vless.Settings{ID: credential},
					}},
				}},
			}}}},
			Settings: clientSettings{Selected: exit.ID},
		}
		candidates, ordered := state.groupCandidates()
		if len(ordered) != 3 || candidates[ordered[2]].node == nil {
			t.Fatalf("imported Auto node missing from group picker: %v", ordered)
		}
		state.ServerGroups = []serverGroup{{ID: "group", Name: "First hop", Primary: []string{"primary"}, Reserve: ordered[2]}}
		state.Settings.Routing = json.RawMessage(`{"defaultAction":"tunnel","viaProfiles":{"hy2":"group"}}`)
		journal := assertVPNStateRoundTripWithLog(t, encodeNetworkTestState(t, state), endpoint.URL, false, func(active *core.Instance) {
			probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			defer probe.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			status, _ := (probeTarget{node: candidates[ordered[2]].node}).measure(ctx, probe.URL, active)
			if status != "ok" {
				t.Fatalf("test via temporary outbound in active VPN: %s", status)
			}
		})
		trace := journal.snapshot()
		var events []trafficEvent
		if err := json.Unmarshal([]byte(trace), &events); err != nil {
			t.Fatal(err)
		}
		var route, reserve bool
		for _, event := range events {
			if event.Flow != 17 {
				t.Fatalf("unexpected observation or unrelated flow in trace: %s", trace)
			}
			route = route || event.Stage == "route" && event.Profile == exit.Name && event.Rule == "Остальной трафик"
			reserve = reserve || event.Stage == "hop" && strings.Contains(event.Profile, "First hop · Imported Auto") &&
				strings.Contains(event.Profile, "(резерв)")
		}
		if !route || !reserve || strings.Contains(trace, credential) || strings.Contains(trace, auth) {
			t.Fatalf("want correlated route and actual reserve without credentials: %s", trace)
		}
		t.Run("RecoverStalledUDP", func(t *testing.T) {
			relay, stall := stallableUDPRelay(t, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)), 0)
			state.Subscriptions[0].Snapshot.Servers[0].Ports = fmt.Sprint(relay.Port())
			testVPNChainRecovery(t, encodeNetworkTestState(t, state), endpoint.URL, stall)
		})
	})
}

func startUDPEcho(t *testing.T) string {
	t.Helper()
	echo, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		packet := make([]byte, 65535)
		for {
			n, from, err := echo.ReadFromUDPAddrPort(packet)
			if err != nil {
				return
			}
			if _, err := echo.WriteToUDPAddrPort(packet[:n], from); err != nil {
				return
			}
		}
	}()
	return echo.LocalAddr().String()
}

func startRealityEntry(t *testing.T, target string, geckoPort int, flow string) hysteria.Profile {
	t.Helper()
	const credential = "00000000-0000-4000-8000-000000000004"
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	startVPNTestServer(t, fmt.Sprintf(`{"log":{"loglevel":"none","access":"none"},
		"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"vless",
		  "settings":{"decryption":"none","clients":[{"id":%q,"flow":%q}]},
		  "streamSettings":{"network":"tcp","security":"reality","realitySettings":{
		    "target":%q,"serverNames":["example.org"],"privateKey":%q,"shortIds":["abcd"]}}}],
		"outbounds":[{"protocol":"freedom","settings":{"redirect":"127.0.0.1:%d",
		  "finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}]}`,
		port, credential, flow, target, base64.RawURLEncoding.EncodeToString(key.Bytes()), geckoPort))
	// REALITY inspects the local TLS target asynchronously. A connection made
	// before that completes can spend the entire HTTP timeout waiting for it.
	deadline := time.Now().Add(5 * time.Second)
	for alpn := range 3 {
		for {
			value, _ := reality.GlobalPostHandshakeRecordsLens.Load(fmt.Sprintf("%s example.org %d", target, alpn))
			if _, ready := value.([]int); ready {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("local REALITY entry was not ready")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return hysteria.Profile{
		ID: "reality", Name: "REALITY entry", Protocol: hysteria.ProtoVLESS, Host: "127.0.0.1", Ports: fmt.Sprint(port),
		VLESS: vless.Settings{ID: credential, Flow: flow, Security: "reality", SNI: "example.org",
			PublicKey: base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()), ShortID: "abcd"},
	}
}

// The relay drops packets from the original Hysteria UDP socket but still
// serves a fresh socket after recovery.
func stallableUDPRelay(t *testing.T, server netip.AddrPort, maxUpload int) (netip.AddrPort, func()) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	var stalled atomic.Bool
	go func() {
		data := make([]byte, 65535)
		var client, old netip.AddrPort
		for {
			n, from, err := conn.ReadFromUDPAddrPort(data)
			if err != nil {
				return
			}
			if stalled.Load() && !old.IsValid() {
				old = client
			}
			if from == server {
				if client.IsValid() && client != old {
					_, _ = conn.WriteToUDPAddrPort(data[:n], client)
				}
			} else if from != old && (maxUpload == 0 || n <= maxUpload) {
				client = from
				_, _ = conn.WriteToUDPAddrPort(data[:n], server)
			}
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr).AddrPort(), func() { stalled.Store(true) }
}

func testVPNChainRecovery(t *testing.T, raw, endpoint string, stall func()) {
	t.Helper()
	plan, err := NewVPNPlan(raw, false)
	if err != nil {
		t.Fatal(err)
	}
	config, err := plan.configuration(t.Context(), false, vpnResolveForTest)
	if err != nil {
		t.Fatal(err)
	}
	start := func() *VPNSession {
		ctx, cancel := context.WithCancel(t.Context())
		config.health.restart()
		instance, err := config.start(ctx, nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cancel()
			if instance.IsRunning() {
				_ = instance.Close()
			}
		})
		return &VPNSession{ctx: ctx, cancel: cancel, instance: instance, health: config.health}
	}
	first := start()
	if got := first.checkChains(time.Second, endpoint); got != "idle" {
		t.Fatalf("must wait for user traffic, got %q", got)
	}
	user := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			dest, err := xnet.ParseDestination("tcp:" + addr)
			if err != nil {
				return nil, err
			}
			ctx = xctx.ContextWithID(ctx, 21)
			ctx = session.ContextWithInbound(ctx, &session.Inbound{Tag: "hyroute-tun"})
			return core.Dial(ctx, first.instance, dest)
		},
	}}
	response, err := user.Get(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if got := first.checkChains(2*time.Second, endpoint); got != "healthy" {
		t.Fatalf("working chain reported %q", got)
	}
	probeStarted := make(chan struct{}, 1)
	releaseProbe := make(chan struct{})
	blockedEndpoint := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case probeStarted <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-releaseProbe:
		}
	}))
	defer blockedEndpoint.Close()
	defer close(releaseProbe)
	const probeTimeout = 800 * time.Millisecond
	probeResult := make(chan string, 1)
	go func() { probeResult <- first.checkChains(probeTimeout, blockedEndpoint.URL) }()
	select {
	case <-probeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked health probe never reached its endpoint")
	}
	response, err = user.Get(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || string(body) != "hyroute-vpn-test" {
		t.Fatalf("ordinary traffic did not succeed during the blocked probe: %v", err)
	}
	if got := <-probeResult; got != "healthy" {
		t.Fatalf("blocked health endpoint marked a chain carrying traffic %q", got)
	}
	started := time.Now()
	if got := first.checkChains(probeTimeout, blockedEndpoint.URL, endpoint); got != "healthy" || time.Since(started) >= probeTimeout {
		t.Fatalf("working backup endpoint had to wait for the blocked endpoint: %q after %s", got, time.Since(started))
	}
	stall()
	for _, want := range []string{"failed", "restart"} {
		if got := first.checkChains(400*time.Millisecond, endpoint); got != want {
			t.Fatalf("silently stalled UDP chain reported %q, want %q", got, want)
		}
	}
	if !first.instance.IsRunning() {
		t.Fatal("the first engine must still be running during the silent transport stall")
	}
	first.cancel()
	if err := first.instance.Close(); err != nil {
		t.Fatal(err)
	}
	if got := start().checkChains(3*time.Second, endpoint); got != "healthy" {
		t.Fatalf("fresh chain must work while the original UDP socket is still blocked, got %q", got)
	}
}

func vpnResolveForTest(_ context.Context, host string) netip.Addr {
	ip, _ := netip.ParseAddr(host)
	return ip
}

func assertGeckoDatagrams(t *testing.T, raw string, android bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	plan, err := NewVPNPlan(raw, android)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := plan.configuration(ctx, false, vpnResolveForTest)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := cfg.start(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	// Only the server knows the actual echo port. A direct dial cannot pass.
	ctx = session.ContextWithInbound(ctx, &session.Inbound{Tag: "hyroute-tun"})
	conn, err := core.Dial(ctx, engine, xnet.UDPDestination(xnet.ParseAddress("127.0.0.1"), 1))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Xray's virtual connection ignores SetDeadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	buf := make([]byte, 4096)
	for _, size := range []int{32, 512, 1024, 1200, 1400} {
		want := make([]byte, size)
		for i := range want {
			want[i] = byte(i + size/32)
		}
		if n, err := conn.Write(want); err != nil || n != size {
			t.Fatalf("Gecko UDP write %d: n=%d err=%v", size, n, err)
		}
		n, err := conn.Read(buf)
		if err != nil || !bytes.Equal(buf[:n], want) {
			t.Fatalf("Gecko UDP echo %d: n=%d err=%v ctx=%v", size, n, err, ctx.Err())
		}
	}
}

func testLiveSwitch(t *testing.T, android bool, a, b hysteria.Profile, url string) {
	state := clientState{Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: []hysteria.Profile{a, b}}}}, Settings: clientSettings{Selected: a.ID}}
	plan, err := NewVPNPlan(encodeNetworkTestState(t, state), android)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := plan.configuration(t.Context(), false, vpnResolveForTest)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	engine, err := cfg.start(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &VPNSession{instance: engine, ctx: ctx, cancel: cancel, traffic: cfg.traffic}
	vpnRuntime.Lock()
	if vpnRuntime.session != nil {
		vpnRuntime.Unlock()
		_ = engine.Close()
		t.Fatal("unexpected active tunnel")
	}
	vpnRuntime.session = s
	vpnRuntime.Unlock()
	defer func() {
		if ActiveVPNServer() != "" {
			t.Error("stopped session retained its active profile")
		}
	}()
	defer s.Stop()
	if !android {
		s.SetTrafficLogging(true)
	}
	var connections atomic.Uint32
	client := func() *http.Client {
		tr := &http.Transport{DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			dest, err := xnet.ParseDestination("tcp:" + address)
			if err != nil {
				return nil, err
			}
			ctx = xctx.ContextWithID(ctx, xctx.ID(connections.Add(1)))
			return core.Dial(session.ContextWithInbound(ctx, &session.Inbound{Tag: "hyroute-tun"}), engine, dest)
		}}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr, Timeout: 5 * time.Second}
	}
	check := func(c *http.Client, want string) {
		t.Helper()
		resp, err := c.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || string(data) != want {
			t.Fatalf("got %q (%v), want %q", data, err, want)
		}
	}
	first := client()
	check(first, "hyroute-vpn-test")
	state.Settings.Selected = b.ID
	state.Settings.SplitDNS = &splitDNSSettings{}
	if SwitchVPNServer(encodeNetworkTestState(t, state)) || ActiveVPNServer() != a.ID {
		t.Fatal("split DNS refusal changed the active profile")
	}
	state.Settings.SplitDNS = nil
	state.Settings.Routing = json.RawMessage(`{"defaultAction":"direct"}`)
	if SwitchVPNServer(encodeNetworkTestState(t, state)) {
		t.Fatal("accepted routing changes")
	}
	state.Settings.Routing = json.RawMessage(`{"defaultAction":"tunnel","rules":[],"viaProfiles":{}}`)
	if !SwitchVPNServer(encodeNetworkTestState(t, state)) || ActiveVPNServer() != b.ID {
		t.Fatal("selection rejected")
	}
	check(first, "hyroute-vpn-test")
	if connections.Load() != 1 {
		t.Fatal("original TCP connection replaced")
	}
	second := client()
	check(second, "gecko")
	if !android && !strings.Contains(s.TrafficEvents(), b.Name) {
		t.Fatal("missing journal label")
	}
	state.Settings.Selected = "missing"
	if SwitchVPNServer(encodeNetworkTestState(t, state)) {
		t.Fatal("accepted missing server")
	}
	state.Settings.Selected = a.ID
	if !SwitchVPNServer(encodeNetworkTestState(t, state)) {
		t.Fatal("could not restore A")
	}
	check(second, "gecko")
	check(client(), "hyroute-vpn-test")
	if connections.Load() != 3 {
		t.Fatal("unexpected redial")
	}
}

func startVPNTestServer(t *testing.T, raw string) {
	t.Helper()
	config, err := core.LoadConfig("json", strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	server, err := core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	if err = server.Start(); err != nil {
		t.Fatal(err)
	}
}

func assertVPNRoundTrip(t *testing.T, profile hysteria.Profile, target string) {
	t.Helper()
	state := clientState{Subscriptions: []savedSubscription{{Snapshot: importedSubscription{
		Servers: []hysteria.Profile{profile},
	}}}, Settings: clientSettings{Selected: profile.ID}}
	assertVPNStateRoundTrip(t, encodeNetworkTestState(t, state), target)
}

func encodeNetworkTestState(t *testing.T, state clientState) string {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func assertVPNStateRoundTrip(t *testing.T, raw, target string) {
	t.Helper()
	assertVPNStateRoundTripWithLog(t, raw, target, false, nil)
}

func assertVPNStateRoundTripWithLog(t *testing.T, raw, target string, android bool, before func(*core.Instance)) *trafficJournal {
	t.Helper()
	plan, err := NewVPNPlan(raw, android)
	if err != nil {
		t.Fatal(err)
	}
	clientConfig, err := plan.configuration(context.Background(), false, vpnResolveForTest)
	if err != nil {
		t.Fatal(err)
	}
	if clientConfig.xray["inbounds"] != nil {
		t.Fatal("unexpected client listener")
	}
	if strings.Contains(fmt.Sprint(clientConfig.xray["routing"]), "bittorrent") {
		t.Fatal("subscription routing must not override the user")
	}
	if before != nil {
		clientConfig.traffic.enabled.Store(true)
	}
	engine, err := clientConfig.start(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	if before != nil {
		before(engine)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			ctx = xctx.ContextWithID(ctx, 17)
			ctx = session.ContextWithInbound(ctx, &session.Inbound{Tag: "hyroute-tun"})
			dest, err := xnet.ParseDestination("tcp:" + address)
			if err != nil {
				return nil, err
			}
			return core.Dial(ctx, engine, dest)
		},
	}}
	response, err := client.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "hyroute-vpn-test" {
		t.Fatalf("request did not reach the VPN egress: %v", err)
	}
	return clientConfig.traffic
}
