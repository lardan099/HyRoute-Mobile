package mobile

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lardan099/hyroute-mobile/internal/hysteria"
	"github.com/lardan099/hyroute-mobile/internal/vless"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/internet"
)

const probeTag = "hyroute-probe"

type probeHandlerKey struct{}

// Xray reports transport failures before closing the stream. HTTP otherwise
// sees only EOF. Keep a fixed status code, never profile data or raw errors.
type probeFailure chan string

func (f probeFailure) SubmitError(err error) {
	select {
	case f <- probeFailureStatus(err):
	default:
	}
}

func probeFailureStatus(err error) string {
	var certificate *tls.CertificateVerificationError
	message := err.Error()
	switch {
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETDOWN):
		return "unreachable"
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES):
		return "denied"
	case errors.Is(err, syscall.EMSGSIZE):
		return "mtu"
	case errors.As(err, &certificate), strings.Contains(message, "peer cert is"), strings.Contains(message, "x509:"):
		return "certificate"
	case strings.Contains(message, "auth failed code "):
		return "auth"
	case strings.Contains(message, "timeout: no recent network activity"), strings.Contains(message, "timeout: handshake did not complete"):
		return "quic_timeout"
	case strings.Contains(message, "tls:"), strings.Contains(message, "CRYPTO_ERROR"):
		return "tls"
	default:
		return "connection"
	}
}

// probeOutbound dispatches a test through its private handler without changing
// the active VPN's outbound manager or exposing the test port.
type probeOutbound struct{}

func (probeOutbound) Process(ctx context.Context, link *transport.Link, _ internet.Dialer) error {
	handler, ok := ctx.Value(probeHandlerKey{}).(outbound.Handler)
	if !ok {
		return errors.New("missing probe handler")
	}
	handler.Dispatch(ctx, link)
	return nil
}

type probeTarget struct {
	profile hysteria.Profile
	node    *vless.Node
	chain   *clientState
}

type probeResult struct {
	ProfileID string `json:"profileId"`
	Name      string `json:"name"`
	Host      string `json:"host,omitempty"`
	Status    string `json:"status"`
	Millis    int64  `json:"ms,omitempty"`
	Family    string `json:"family,omitempty"`
	Attempts  int    `json:"attempts,omitempty"`
	UDPStatus string `json:"udpStatus,omitempty"`
	UDPMillis int64  `json:"udpMs,omitempty"`
}

// ProbeBatch runs a bounded number of independent HTTPS checks and publishes
// partial results without exposing the underlying connection configurations.
type ProbeBatch struct {
	mu      sync.Mutex
	results []probeResult
	done    bool
	cancel  context.CancelFunc
}

// StartProbe checks a subscription or a selected profile (including all its nodes).
func StartProbe(raw, scope, id, journal string) (*ProbeBatch, error) {
	return startProbe(raw, scope, id, journal, vless.ProbeURL)
}

func startProbe(raw, scope, id, journal, targetURL string) (*ProbeBatch, error) {
	state, err := decodeClientState(raw)
	if err != nil {
		return nil, err
	}
	detailed := scope == "diagnostic"
	if detailed {
		scope = "profile"
	}
	if (scope != "subscription" && scope != "profile") || id == "" {
		return nil, errors.New("выберите сервер или подписку")
	}
	var targets []probeTarget
	var results []probeResult
	var routes routingConfig
	if data := state.Settings.Routing; len(data) != 0 && json.Unmarshal(data, &routes) != nil {
		return nil, errVPNRules
	}
	targetFor := func(profile hysteria.Profile, node *vless.Node) probeTarget {
		target := probeTarget{profile: profile, node: node}
		if node == nil && routes.ViaProfiles[profile.ID] != "" {
			target.chain = &state
		}
		return target
	}
	if len(state.ServerGroups) > 0 {
		servers, _ := state.groupCandidates()
		for _, group := range state.ServerGroups {
			if !(scope == "profile" && id == group.ID || scope == "subscription" && id == groupSubscriptionID) {
				continue
			}
			for _, member := range group.memberIDs() {
				candidate, ok := servers[member]
				if !ok {
					continue
				}
				targets = append(targets, targetFor(candidate.profile, candidate.node))
				results = append(results, probeResult{ProfileID: group.ID, Name: candidate.profile.Name, Host: candidate.profile.Host, Status: "pending"})
			}
		}
	}
	for _, item := range state.Subscriptions {
		if scope == "subscription" && item.ID != id {
			continue
		}
		for _, profile := range item.Snapshot.Servers {
			if profile.Missing || (scope == "profile" && profile.ID != id) {
				continue
			}
			if profile.Balance == nil {
				targets = append(targets, targetFor(profile, nil))
				results = append(results, probeResult{ProfileID: profile.ID, Name: profile.Name, Host: profile.Host, Status: "pending"})
				continue
			}
			for i := range profile.Balance.Nodes {
				node := &profile.Balance.Nodes[i]
				targets = append(targets, probeTarget{node: node})
				results = append(results, probeResult{ProfileID: profile.ID, Name: fmt.Sprintf("%s · узел %d", profile.Name, i+1), Host: node.Host, Status: "pending"})
			}
		}
	}
	if len(targets) == 0 {
		return nil, errors.New("нет доступных серверов для проверки")
	}
	var udpAddr netip.AddrPort
	if detailed {
		if len(targets) != 1 || targets[0].node != nil || targets[0].profile.ID != id || targets[0].profile.IsVLESS() {
			return nil, errors.New("для проверки UDP выберите отдельный сервер Hysteria 2")
		}
		udpAddr = netip.AddrPortFrom(netip.MustParseAddr(vpnDNS), 53)
	}
	ctx, cancel := context.WithCancel(context.Background())
	batch := &ProbeBatch{results: results, cancel: cancel}
	RecordVPNEvent(journal, "probe_start")
	go batch.run(ctx, targets, targetURL, journal, udpAddr)
	return batch, nil
}

func (b *ProbeBatch) run(ctx context.Context, targets []probeTarget, url, journal string, udpAddr netip.AddrPort) {
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(len(targets), 4) {
		workers.Go(func() {
			for index := range jobs {
				b.mu.Lock()
				b.results[index].Status = "running"
				b.mu.Unlock()
				check, cancel := context.WithTimeout(ctx, 7*time.Second)
				result := targets[index].diagnose(check, url, nil, udpAddr, net.DefaultResolver.LookupNetIP)
				if ctx.Err() != nil {
					result = probeResult{Status: "cancelled"}
				} else if check.Err() == context.DeadlineExceeded && result.Status != "ok" && result.Status != "response" {
					result.Status = "timeout"
				}
				cancel()
				b.mu.Lock()
				prior := b.results[index]
				result.ProfileID, result.Name, result.Host = prior.ProfileID, prior.Name, prior.Host
				b.results[index] = result
				b.mu.Unlock()
			}
		})
	}
schedule:
	for index := range targets {
		select {
		case jobs <- index:
		case <-ctx.Done():
			break schedule
		}
	}
	close(jobs)
	workers.Wait()
	if ctx.Err() != nil {
		RecordVPNEvent(journal, "probe_cancel")
	} else {
		RecordVPNEvent(journal, "probe_done")
	}
	b.mu.Lock()
	for i := range b.results {
		if b.results[i].Status == "pending" {
			b.results[i].Status = "cancelled"
		}
	}
	b.done = true
	b.mu.Unlock()
	b.cancel()
}

func (b *ProbeBatch) Snapshot() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, _ := json.Marshal(struct {
		Done    bool          `json:"done"`
		Results []probeResult `json:"results"`
	}{b.done, b.results})
	return string(data)
}

func (b *ProbeBatch) Cancel() { b.cancel() }

func (p probeTarget) measure(ctx context.Context, url string, active *core.Instance) (string, int64) {
	r := p.diagnose(ctx, url, active, netip.AddrPort{}, net.DefaultResolver.LookupNetIP)
	return r.Status, r.Millis
}

func (p probeTarget) diagnose(ctx context.Context, url string, active *core.Instance, udpAddr netip.AddrPort, lookup addressLookup) probeResult {
	if p.chain != nil {
		return p.diagnoseChain(ctx, url, active, udpAddr)
	}
	host := p.profile.Host
	if p.node != nil {
		host = p.node.Host
	}
	ips := vpnAddresses(ctx, host, lookup)
	result := probeResult{Status: "dns"}
	for index, ip := range ips {
		if ctx.Err() != nil {
			break
		}
		check := ctx
		if index == 0 && len(ips) > 1 {
			budget := 3500 * time.Millisecond
			if deadline, ok := ctx.Deadline(); ok {
				budget = min(budget, time.Until(deadline)/2)
			}
			var cancel context.CancelFunc
			check, cancel = context.WithTimeout(ctx, budget)
			defer cancel()
		}
		result = p.checkAddress(ctx, check, ip, url, active, udpAddr)
		result.Attempts = index + 1
		result.Family = "IPv6"
		if ip.Is4() {
			result.Family = "IPv4"
		}
		switch result.Status {
		case "ok":
			if len(ips) > 1 && ctx.Err() == nil {
				successfulProbes.remember(host, ip)
			}
			return result
		case "connection", "unreachable", "timeout", "quic_timeout", "mtu":
			continue
		default:
			// A second IP must not hide a TLS, authentication or policy error.
			return result
		}
	}
	return result
}

func (p probeTarget) checkAddress(ctx, httpCtx context.Context, ip netip.Addr, url string, active *core.Instance, udpAddr netip.AddrPort) probeResult {
	tag := probeTag + "-" + rand.Text()
	var proxySettings map[string]any
	var err error
	if p.node != nil {
		proxySettings, err = p.node.Outbound(ip, tag)
	} else {
		proxySettings, err = profileOutbound(p.profile, ip, tag)
	}
	if err != nil {
		return probeResult{Status: "configuration"}
	}
	config, err := json.Marshal(map[string]any{
		"log": map[string]any{"loglevel": "none", "access": "none"}, "outbounds": []any{proxySettings},
	})
	if err != nil {
		return probeResult{Status: "configuration"}
	}
	dial, closeProbe, err := startProbeOutbound(active, config, tag)
	if err != nil {
		return probeResult{Status: "configuration"}
	}
	defer closeProbe()
	return measureRoute(ctx, httpCtx, url, dial, udpAddr)
}

func measureRoute(ctx, httpCtx context.Context, url string, dial probeDial, udpAddr netip.AddrPort) probeResult {
	status, ms := measureHTTP(httpCtx, url, dial)
	result := probeResult{Status: status, Millis: ms}
	if udpAddr.IsValid() {
		result.UDPStatus = "skipped"
		if status == "ok" || status == "response" {
			result.UDPStatus, result.UDPMillis = measureUDP(ctx, dial, udpAddr)
		}
	}
	return result
}

type probeDial func(context.Context, xnet.Destination) (net.Conn, error)

func measureHTTP(ctx context.Context, url string, dial probeDial) (string, int64) {
	failure := make(probeFailure, 1)
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			dest, err := xnet.ParseDestination("tcp:" + addr)
			if err != nil {
				return nil, err
			}
			return dial(session.TrackedConnectionError(ctx, failure), dest)
		},
	}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "configuration", 0
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	started := time.Now()
	response, err := client.Do(request)
	if err != nil {
		select {
		case status := <-failure:
			return status, 0
		default:
			return probeFailureStatus(err), 0
		}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return "response", 0
	}
	return "ok", max(1, time.Since(started).Milliseconds())
}

func startProbeOutbound(active *core.Instance, config []byte, tag string) (func(context.Context, xnet.Destination) (net.Conn, error), func(), error) {
	if active == nil {
		offlineProbe.RLock()
		defer offlineProbe.RUnlock()
		vpnRuntime.Lock()
		if vpnRuntime.session == nil {
			instance, err := core.StartInstance("json", config)
			vpnRuntime.Unlock()
			if err != nil {
				return nil, nil, err
			}
			return func(ctx context.Context, dest xnet.Destination) (net.Conn, error) {
				return core.Dial(session.SetForcedOutboundTagToContext(ctx, tag), instance, dest)
			}, func() { _ = instance.Close() }, nil
		}
		active = vpnRuntime.session.instance
		vpnRuntime.Unlock()
	}
	// Creating a second Xray instance would replace the process-wide outbound
	// manager used for chain dials. Give each test an isolated outbound instead.
	parsed, err := core.LoadConfig("json", bytes.NewReader(config))
	if err != nil {
		return nil, nil, err
	}
	created, err := core.CreateObject(active, parsed.Outbound[0])
	if err != nil {
		return nil, nil, err
	}
	handler := created.(outbound.Handler)
	if err := handler.Start(); err != nil {
		_ = handler.Close()
		return nil, nil, err
	}
	return func(ctx context.Context, dest xnet.Destination) (net.Conn, error) {
		ctx = context.WithValue(ctx, probeHandlerKey{}, handler)
		return core.Dial(session.SetForcedOutboundTagToContext(ctx, probeTag), active, dest)
	}, func() { _ = handler.Close() }, nil
}
