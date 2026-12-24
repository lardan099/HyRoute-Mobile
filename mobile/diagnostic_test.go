package mobile

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/lardan099/hyroute-mobile/internal/hysteria"
	xnet "github.com/xtls/xray-core/common/net"
	"golang.org/x/net/dns/dnsmessage"
)

func TestProbeAddresses(t *testing.T) {
	a, b, c := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("2001:db8::1")
	if got := vpnAddresses(t.Context(), "::ffff:192.0.2.1", nil); len(got) != 1 || got[0] != a {
		t.Fatal(got)
	}
	calls := 0
	got := vpnAddresses(t.Context(), "test.invalid", func(context.Context, string, string) ([]netip.Addr, error) {
		calls++
		if calls == 1 {
			return nil, &net.DNSError{IsTemporary: true}
		}
		return []netip.Addr{a, b, c}, nil
	})
	if calls != 2 || len(got) != 2 || got[0] != a || got[1] != c {
		t.Fatal(calls, got)
	}
	calls = 0
	vpnAddresses(t.Context(), "none.invalid", func(context.Context, string, string) ([]netip.Addr, error) {
		calls++
		return nil, &net.DNSError{IsNotFound: true}
	})
	if calls != 1 {
		t.Fatal(calls)
	}
	now := time.Now().UnixMilli()
	h := addressHints{seen: map[string]int64{hintKey("h", b): now - hintTTL.Milliseconds(), hintKey("h", c): now + 60000}}
	if h.rank("h", []netip.Addr{a, b, c})[0] != a || len(h.seen) != 0 {
		t.Fatal("expired or future hint used")
	}
	h.remember("h", b)
	if h.rank("H", []netip.Addr{a, b, c})[0] != b || h.rank("h", []netip.Addr{c, a})[0] != c || h.rank("other", []netip.Addr{a, b})[0] != a {
		t.Fatal("rank must use fresh DNS for the same host")
	}
}

func testProbeFallback(t *testing.T, profile hysteria.Profile, url string) {
	profile.Host = "dual.localhost"
	a, b := netip.MustParseAddr("::1"), netip.MustParseAddr("127.0.0.1")
	lookup := func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{a, b}, nil }
	clearHint := func() {
		successfulProbes.Lock()
		delete(successfulProbes.seen, hintKey(profile.Host, b))
		successfulProbes.Unlock()
	}
	t.Cleanup(clearHint)
	for _, attempts := range []int{2, 1} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		got := (probeTarget{profile: profile}).diagnose(ctx, url, nil, netip.AddrPort{}, lookup)
		cancel()
		if got.Status != "ok" || got.Attempts != attempts || got.Family != "IPv4" || got.UDPStatus != "" {
			t.Fatalf("expected %d attempts, got %+v", attempts, got)
		}
		raw := VPNProbeHints()
		if raw == "" || strings.Contains(raw, profile.Host) || strings.Contains(raw, b.String()) {
			t.Fatal("missing or plaintext hint")
		}
		clearHint()
		ImportVPNProbeHints(raw)
	}
}

func testGeckoDiagnostic(t *testing.T, raw string) {
	state, err := decodeClientState(raw)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer endpoint.Close()
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	go func() {
		var data [2048]byte
		n, peer, err := sock.ReadFromUDP(data[:])
		var q dnsmessage.Message
		if err != nil || q.Unpack(data[:n]) != nil || len(q.Questions) != 1 || q.Questions[0].Name.String() != "." || q.Questions[0].Type != dnsmessage.TypeNS {
			return
		}
		q.Response = true
		wire, _ := q.Pack()
		_, _ = sock.WriteToUDP(wire, peer)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	p := probeTarget{profile: state.Subscriptions[0].Snapshot.Servers[0]}
	got := p.diagnose(ctx, endpoint.URL, nil, sock.LocalAddr().(*net.UDPAddr).AddrPort(), net.DefaultResolver.LookupNetIP)
	if got.Status != "ok" || got.UDPStatus != "ok" || got.UDPMillis <= 0 || got.Attempts != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestProbeUDP(t *testing.T) {
	for _, want := range []string{"ok", "dns_error", "timeout"} {
		t.Run(want, func(t *testing.T) {
			client, server := net.Pipe()
			defer server.Close()
			go func() {
				var data [2048]byte
				n, err := server.Read(data[:])
				var q dnsmessage.Message
				if err != nil || q.Unpack(data[:n]) != nil || len(q.Questions) != 1 {
					return
				}
				send := func() { wire, _ := q.Pack(); _, _ = server.Write(wire) }
				send()
				q.Response = true
				q.ID++
				send()
				q.ID--
				q.Questions[0].Type = dnsmessage.TypeA
				send()
				q.Questions[0].Type = dnsmessage.TypeNS
				if want == "timeout" {
					return
				}
				if want == "dns_error" {
					q.RCode = dnsmessage.RCodeRefused
				}
				send()
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			defer cancel()
			got, _ := measureUDP(ctx, func(context.Context, xnet.Destination) (net.Conn, error) { return client, nil }, netip.MustParseAddrPort("127.0.0.1:53"))
			if got != want {
				t.Fatal(got)
			}
		})
	}
}
