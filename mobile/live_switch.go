package mobile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"strconv"
	"time"

	"github.com/lardan099/hyroute-mobile/internal/hysteria"
	"github.com/lardan099/hyroute-mobile/internal/rules"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/routing"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Each extra outbound can own a QUIC connection pool until the VPN stops.
const maxLiveOutbounds = 16

func (s clientState) switchKey(routingJSON []byte, android bool) [32]byte {
	s = s.recovery()
	s.Settings.Selected = ""
	s.Settings.Routing = routingJSON
	if android && s.Settings.AppScope == "" {
		s.Settings.AppScope = "all"
	}
	data, _ := json.Marshal(s)
	return sha256.Sum256(data)
}

// ActiveVPNServer returns the profile ID currently used for new flows.
// It can differ from the saved selection until the VPN is restarted.
func ActiveVPNServer() string {
	vpnRuntime.Lock()
	defer vpnRuntime.Unlock()
	if s := vpnRuntime.session; s != nil {
		r := s.instance.GetFeature(routing.RouterType()).(*vpnFlowRouter)
		return r.active.Load().selected
	}
	return ""
}

// SwitchVPNServer applies a selection-only change. False leaves the current
// route intact and tells the app to keep its normal reconnect action available.
func SwitchVPNServer(raw string) bool {
	vpnRuntime.Lock()
	s := vpnRuntime.session
	vpnRuntime.Unlock()
	if s == nil {
		return false
	}
	state, err := decodeClientState(raw)
	if err != nil || state.Settings.Selected == "" || state.Settings.SplitDNS != nil {
		return false
	}
	cfg := routingConfig{Config: rules.Config{DefaultAction: rules.Tunnel}}
	if data := state.Settings.Routing; len(data) != 0 && json.Unmarshal(data, &cfg) != nil {
		return false
	}
	if len(cfg.Rules) == 0 {
		cfg.Rules = nil
	}
	rulesJSON, err := json.Marshal(cfg)
	if err != nil || len(cfg.ViaProfiles) != 0 {
		return false
	}
	id := state.Settings.Selected
	vpnRuntime.Lock()
	if vpnRuntime.session != s {
		vpnRuntime.Unlock()
		return false
	}
	r := s.instance.GetFeature(routing.RouterType()).(*vpnFlowRouter)
	current := r.active.Load()
	vpnRuntime.Unlock()
	if current.selected == id || current.splitDNS != nil || current.switchKey != state.switchKey(rulesJSON, current.android) {
		return false
	}
	// Match NewVPNPlan's handling of duplicate IDs. Group membership and
	// upstream chains require preparation of additional routing resources.
	var target, previous hysteria.Profile
	for _, sub := range state.Subscriptions {
		for _, profile := range sub.Snapshot.Servers {
			if profile.Missing {
				continue
			}
			switch profile.ID {
			case id:
				target = profile
			case current.selected:
				previous = profile
			}
		}
	}
	if previous.ID == "" || previous.Balance != nil || target.ID == "" || target.Balance != nil || target.Validate() != nil {
		return false
	}
	tag := current.tags[id]
	var handler *core.OutboundHandlerConfig
	if tag == "" {
		ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
		defer cancel()
		ip := vpnResolve(ctx, target.Host)
		if !ip.IsValid() {
			return false
		}
		tag = "hyroute-live-" + strconv.Itoa(len(current.tags))
		out, err := profileOutbound(target, ip, tag)
		if err != nil {
			return false
		}
		data, err := json.Marshal(map[string]any{"outbounds": []any{out}})
		if err != nil {
			return false
		}
		config, err := core.LoadConfig("json", bytes.NewReader(data))
		if err != nil || len(config.Outbound) != 1 {
			return false
		}
		handler = config.Outbound[0]
	}
	// No network lookups under the lifecycle lock. A stale completion must
	// never publish into a replacement tunnel or undo a newer selection.
	vpnRuntime.Lock()
	defer vpnRuntime.Unlock()
	if vpnRuntime.session != s || r.active.Load() != current {
		return false
	}
	if handler != nil {
		if r.added >= maxLiveOutbounds {
			return false
		}
		if journal := r.journal; journal != nil {
			index := len(journal.proxies)
			journal.proxies = append(journal.proxies, trafficProxy{tag: tag, label: journalProfileName(target), config: handler.ProxySettings})
			handler.ProxySettings = serial.ToTypedMessage(wrapperspb.UInt32(uint32(index)))
		}
		if err := core.AddOutboundHandler(s.instance, handler); err != nil {
			if r.journal != nil {
				r.journal.proxies = r.journal.proxies[:len(r.journal.proxies)-1]
			}
			return false
		}
		r.added++
	}
	// Publish only after Xray owns the new handler. Existing dispatches
	// continue on their original handlers, including pinned rule targets.
	next, router, set := *current, *current.router, *current.router.rules
	next.tags = maps.Clone(current.tags)
	next.tags[id] = tag
	set.Main, next.selected = id, id
	router.rules = &set
	next.router = &router
	r.active.Store(&next)
	return true
}
