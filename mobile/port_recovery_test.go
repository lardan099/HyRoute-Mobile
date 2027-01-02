package mobile

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lardan099/hyroute-mobile/internal/hysteria"
)

// Both ports accept local sends. The first is chosen at random. The relay
// controls which replies can reach the client without leaving localhost.
func testGeckoPortRecovery(t *testing.T, server netip.AddrPort, profile hysteria.Profile, endpoint string, scenario string, entry *hysteria.Profile) {
	t.Helper()
	var firstPort, clientPort, dropped atomic.Uint32
	var changedSocket, secondUsed, disableFirst atomic.Bool
	disableFirst.Store(scenario == "SilentInitial")
	relay := func() uint16 {
		sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sock.Close() })
		port := sock.LocalAddr().(*net.UDPAddr).AddrPort().Port()
		go func() {
			var data [4096]byte
			var client netip.AddrPort
			for {
				n, from, err := sock.ReadFromUDPAddrPort(data[:])
				if err != nil {
					return
				}
				if from == server {
					if client.IsValid() {
						_, _ = sock.WriteToUDPAddrPort(data[:n], client)
					}
					continue
				}
				clientPort.CompareAndSwap(0, uint32(from.Port()))
				if clientPort.Load() != uint32(from.Port()) {
					changedSocket.Store(true)
				}
				firstPort.CompareAndSwap(0, uint32(port))
				first := uint32(port) == firstPort.Load()
				if !first {
					secondUsed.Store(true)
				}
				if (first && disableFirst.Load()) || (!first && scenario == "SilentNext") {
					dropped.Add(1)
					continue
				}
				client = from
				_, _ = sock.WriteToUDPAddrPort(data[:n], server)
			}
		}()
		return port
	}
	profile.Ports = fmt.Sprintf("%d,%d", relay(), relay())
	profile.Obfs = hysteria.Obfs{Type: "gecko", Password: "test-mask"}
	profile.Hop.Interval = "5s"
	state := clientState{Subscriptions: []savedSubscription{{Snapshot: importedSubscription{Servers: []hysteria.Profile{profile}}}}, Settings: clientSettings{Selected: profile.ID}}
	if entry != nil {
		// Only the REALITY server rewrites this address to the relay's
		// actual IP. A direct dial can never satisfy this test.
		state.Subscriptions[0].Snapshot.Servers[0].Host = "127.0.0.2"
		state.Subscriptions[0].Snapshot.Servers = append(state.Subscriptions[0].Snapshot.Servers, *entry)
		state.Settings.Routing = json.RawMessage(`{"defaultAction":"tunnel","viaProfiles":{"hy2":"reality"}}`)
	}
	plan, err := NewVPNPlan(encodeNetworkTestState(t, state), false)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := plan.configuration(t.Context(), false, vpnResolveForTest)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := cfg.start(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	check := func(timeout time.Duration) {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		start := time.Now()
		if status := vpnProbeHTTPStatus(ctx, engine, plan.tags[profile.ID], endpoint); status != 200 {
			t.Fatalf("status %d after %s, dropped %d", status, time.Since(start), dropped.Load())
		}
		t.Logf("HTTP 200 after %s, dropped %d", time.Since(start), dropped.Load())
	}
	check(4500 * time.Millisecond)
	if scenario != "SilentInitial" {
		// Send on the second port after the first scheduled hop.
		disableFirst.Store(scenario == "Switch")
		time.Sleep(5200 * time.Millisecond)
		check(4500 * time.Millisecond)
	}
	if !secondUsed.Load() || (scenario != "Switch" && dropped.Load() == 0) || (entry == nil && changedSocket.Load()) {
		t.Fatalf("second port used %v, dropped %d, changed socket %v", secondUsed.Load(), dropped.Load(), changedSocket.Load())
	}
}
