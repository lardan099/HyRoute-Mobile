package mobile

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"sync"

	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/routing"
)

// Xray's dialerProxy uses a process-wide outbound manager. Only an offline
// chain test needs exclusive use of it. VPN startup cancels that test.
var offlineProbe struct {
	sync.RWMutex
	mu     sync.Mutex
	cancel context.CancelFunc
}

func cancelOfflineProbe() {
	offlineProbe.mu.Lock()
	defer offlineProbe.mu.Unlock()
	if offlineProbe.cancel != nil {
		offlineProbe.cancel()
	}
}

func (p probeTarget) diagnoseChain(ctx context.Context, url string, active *core.Instance, udpAddr netip.AddrPort) probeResult {
	id := p.profile.ID
	if active == nil {
		vpnRuntime.Lock()
		if s := vpnRuntime.session; s != nil {
			active = s.instance
		}
		vpnRuntime.Unlock()
	}
	if active != nil {
		return probeActiveChain(ctx, active, id, url, udpAddr, p.chain)
	}
	// Prepare only the requested endpoint and its upstreams. Unrelated rules
	// may need geodata unavailable to the app outside the Network Extension.
	var cfg routingConfig
	if json.Unmarshal(p.chain.Settings.Routing, &cfg) != nil || cfg.ViaProfiles[id] == "" {
		return probeResult{Status: "configuration"}
	}
	state := p.chain.recovery()
	state.Settings = clientSettings{Selected: id}
	state.Settings.Routing, _ = json.Marshal(map[string]any{"defaultAction": "tunnel", "viaProfiles": cfg.ViaProfiles})
	raw, err := json.Marshal(state)
	if err != nil {
		return probeResult{Status: "configuration"}
	}
	plan, err := NewVPNPlan(string(raw), false)
	if err != nil {
		return probeResult{Status: "configuration"}
	}
	prepared, err := plan.configuration(ctx, false, vpnResolve)
	if err != nil {
		return probeResult{Status: "configuration"}
	}
	prepared.groupProbeURL = url

	offlineProbe.Lock()
	defer offlineProbe.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	offlineProbe.mu.Lock()
	offlineProbe.cancel = cancel
	offlineProbe.mu.Unlock()
	defer func() { offlineProbe.mu.Lock(); offlineProbe.cancel = nil; offlineProbe.mu.Unlock() }()
	vpnRuntime.Lock()
	s := vpnRuntime.session
	vpnRuntime.Unlock()
	if s != nil {
		return probeActiveChain(ctx, s.instance, id, url, udpAddr, p.chain)
	}
	if ctx.Err() != nil {
		return probeResult{Status: "cancelled"}
	}
	instance, err := prepared.start(ctx, nil)
	if err != nil {
		return probeResult{Status: "configuration"}
	}
	defer instance.Close()
	return probeChainTag(ctx, instance, plan.tags[id], url, udpAddr)
}

func probeActiveChain(ctx context.Context, instance *core.Instance, id, url string, udpAddr netip.AddrPort, state *clientState) probeResult {
	r, ok := instance.GetFeature(routing.RouterType()).(*vpnFlowRouter)
	if !ok {
		return probeResult{Status: "chain_inactive"}
	}
	plan := r.active.Load()
	var cfg routingConfig
	if json.Unmarshal(state.Settings.Routing, &cfg) != nil || plan.tags[id] == "" || cfg.ViaProfiles[id] == "" || plan.router.viaProfiles[id] != cfg.ViaProfiles[id] {
		return probeResult{Status: "chain_inactive"}
	}
	return probeChainTag(ctx, instance, plan.tags[id], url, udpAddr)
}

func probeChainTag(ctx context.Context, instance *core.Instance, tag, url string, udpAddr netip.AddrPort) probeResult {
	if tag == "" {
		return probeResult{Status: "configuration"}
	}
	return measureRoute(ctx, ctx, url, func(ctx context.Context, dest xnet.Destination) (net.Conn, error) {
		ctx = session.ContextWithInbound(ctx, &session.Inbound{Tag: probeTag})
		return core.Dial(session.SetForcedOutboundTagToContext(ctx, tag), instance, dest)
	}, udpAddr)
}
