package mobile

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apernet/quic-go"
	"github.com/apernet/quic-go/http3"
	xctx "github.com/xtls/xray-core/common/ctx"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
)

// Expose a single UDP flow from the mobile core to the HTTP/3 client.
type mediaPackets struct {
	net.Conn
	peer net.Addr
}

func (p mediaPackets) ReadFrom(b []byte) (int, net.Addr, error) {
	n, err := p.Read(b)
	return n, p.peer, err
}
func (p mediaPackets) WriteTo(b []byte, _ net.Addr) (int, error) { return p.Write(b) }

func testChainMedia(t *testing.T, raw string, stall func(), beforeHandshake, android bool) {
	data := make([]byte, 2<<20)
	rand.Read(data)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "part.mp3", time.Time{}, bytes.NewReader(data))
	}))
	defer origin.Close()
	udp, err := net.ListenPacket("udp4", origin.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	h3 := &http3.Server{Handler: origin.Config.Handler, TLSConfig: origin.TLS.Clone()}
	go h3.Serve(udp)
	defer h3.Close()
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer probe.Close()
	plan, err := NewVPNPlan(raw, android)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := plan.configuration(t.Context(), false, vpnResolveForTest)
	if err != nil {
		t.Fatal(err)
	}
	cfg.groupProbeURL = probe.URL
	if !android {
		cfg.traffic.enabled.Store(true)
	}
	engine, err := cfg.start(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dest, err := xnet.ParseDestination(network + ":" + addr)
		if err != nil {
			return nil, err
		}
		ctx = xctx.ContextWithID(ctx, 35)
		ctx = session.ContextWithInbound(ctx, &session.Inbound{Tag: "hyroute-tun"})
		return core.Dial(ctx, engine, dest)
	}
	roots := origin.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	for _, protocol := range []string{"HTTPS", "HTTP3"} {
		t.Run(protocol, func(t *testing.T) {
			client := &http.Client{Timeout: 10 * time.Second}
			if protocol == "HTTPS" {
				tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DialContext: dial, DisableKeepAlives: true}
				defer tr.CloseIdleConnections()
				client.Transport = tr
			} else {
				conn, err := dial(t.Context(), "udp", udp.LocalAddr().String())
				if err != nil {
					t.Fatal(err)
				}
				qt := &quic.Transport{Conn: mediaPackets{conn, udp.LocalAddr()}}
				defer qt.Close()
				defer conn.Close()
				tr := &http3.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, Dial: func(ctx context.Context, _ string, tc *tls.Config, qc *quic.Config) (*quic.Conn, error) {
					return qt.DialEarly(ctx, udp.LocalAddr(), tc, qc)
				}}
				defer tr.Close()
				client.Transport = tr
			}
			// A TLS request warms up the shared tunnel first. Lose the VLESS
			// leg either before the QUIC handshake or while seeking.
			failureAt := 2
			if beforeHandshake {
				failureAt = 0
			}
			for i, offset := range []int{0, 1 << 20, 12345} {
				if protocol == "HTTP3" && i == failureAt {
					stall()
				}
				const length = 512 << 10
				req, err := http.NewRequestWithContext(t.Context(), "GET", origin.URL+"/part.mp3", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
				start := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				t.Log(resp.Proto, resp.Status, len(body), time.Since(start))
				if err != nil || resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0 || resp.StatusCode != 206 || !bytes.Equal(body, data[offset:offset+length]) {
					t.Fatalf("range at %d: %v", offset, err)
				}
			}
			if protocol == "HTTP3" && !android {
				var events []trafficEvent
				if err := json.Unmarshal([]byte(cfg.traffic.snapshot()), &events); err != nil {
					t.Fatal(err)
				}
				primary, backup := false, false
				for _, event := range events {
					if event.Stage == "hop" && event.Destination == "udp:"+udp.LocalAddr().String() {
						primary = primary || strings.Contains(event.Profile, "REALITY entry")
						backup = backup || strings.Contains(event.Profile, "Backup")
					}
				}
				if !primary || !backup {
					t.Fatalf("missing media route change: %+v", events)
				}
			}
		})
	}
}
