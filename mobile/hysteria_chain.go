package mobile

import (
	"maps"
	"strings"

	"github.com/lardan099/hyroute-mobile/internal/vless"
)

// Hysteria needs QUIC to its server even when a Vision entry normally blocks
// UDP/443 for clients. Keep that permission on a separate chain-only outbound.
func (p *vpnConfiguration) addHysteriaChainEntries(outbounds []any) []any {
	const suffix = "-via-hysteria"
	byTag := make(map[string]map[string]any, len(outbounds))
	for _, raw := range outbounds {
		out := raw.(map[string]any)
		byTag[out["tag"].(string)] = out
	}
	p.hysteriaGroups = make(map[string]string)
	p.hysteriaVision = make(map[string]string)
	clone := func(out map[string]any) string {
		tag := out["tag"].(string)
		if alias := p.hysteriaVision[tag]; alias != "" {
			return alias
		}
		settings, _ := out["settings"].(map[string]any)
		if out["protocol"] != "vless" || settings["flow"] != vless.FlowVision {
			return ""
		}
		// Xray's imported balancer selects by prefix. Its standalone
		// traffic must never match our UDP/443-only chain aliases.
		alias := "via-hysteria-" + tag
		chained := maps.Clone(out)
		settings = maps.Clone(settings)
		settings["flow"] = vless.FlowVisionUDP443
		chained["tag"], chained["settings"] = alias, settings
		p.labels[alias] = p.labels[tag]
		p.hysteriaVision[tag] = alias
		outbounds = append(outbounds, chained)
		return alias
	}

	for _, raw := range outbounds {
		exit := raw.(map[string]any)
		if exit["protocol"] != "hysteria" {
			continue
		}
		stream, _ := exit["streamSettings"].(map[string]any)
		socket, _ := stream["sockopt"].(map[string]any)
		upstream, _ := socket["dialerProxy"].(string)
		entry := byTag[upstream]
		if entry == nil {
			continue
		}
		if entry["protocol"] != "loopback" {
			if alias := clone(entry); alias != "" {
				socket["dialerProxy"] = alias
			}
			continue
		}
		groupTag := entry["settings"].(map[string]any)["inboundTag"].(string)
		alias := upstream + suffix
		if p.hysteriaGroups[groupTag+suffix] == "" {
			hasVision := false
			for _, member := range byTag {
				tag := member["tag"].(string)
				if (strings.HasPrefix(tag, upstream+"-node-") || tag == upstream+"-reserve") && clone(member) != "" {
					hasVision = true
				}
			}
			if !hasVision {
				continue
			}
			p.hysteriaGroups[groupTag+suffix] = groupTag
			p.balancers[groupTag+suffix] = true
			p.labels[alias] = p.labels[upstream]
			outbounds = append(outbounds, map[string]any{
				"tag": alias, "protocol": "loopback", "settings": map[string]any{"inboundTag": groupTag + suffix},
			})
		}
		socket["dialerProxy"] = alias
	}
	return outbounds
}
