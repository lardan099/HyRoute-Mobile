package mobile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Hints rank fresh DNS results only. They never supply an address, change
// the TLS hostname or survive a restart of both app and extension.
const hintTTL = 2 * time.Minute
const maxProbeHints = 128

type addressHints struct {
	sync.Mutex
	seen map[string]int64
}

var successfulProbes = addressHints{seen: make(map[string]int64)}

func hintKey(host string, addr netip.Addr) string {
	sum := sha256.Sum256([]byte(strings.ToLower(host) + "\x00" + addr.String()))
	return hex.EncodeToString(sum[:])
}

func (h *addressHints) put(key string, stamp int64) {
	if stamp <= h.seen[key] {
		return
	}
	if _, exists := h.seen[key]; !exists && len(h.seen) >= maxProbeHints {
		var oldest string
		for k, t := range h.seen {
			if oldest == "" || t < h.seen[oldest] {
				oldest = k
			}
		}
		if h.seen[oldest] >= stamp {
			return
		}
		delete(h.seen, oldest)
	}
	h.seen[key] = stamp
}

func (h *addressHints) remember(host string, addr netip.Addr) {
	h.Lock()
	defer h.Unlock()
	h.put(hintKey(host, addr), time.Now().UnixMilli())
}

func (h *addressHints) expire(now int64) {
	for key, t := range h.seen {
		if t > now || now-t >= hintTTL.Milliseconds() {
			delete(h.seen, key)
		}
	}
}

// VPNProbeHints passes short-lived rankings from the iOS app to its separate
// packet tunnel process. Do not write these values to the recovery snapshot.
func VPNProbeHints() string {
	h := &successfulProbes
	h.Lock()
	defer h.Unlock()
	h.expire(time.Now().UnixMilli())
	if len(h.seen) == 0 {
		return ""
	}
	data, _ := json.Marshal(h.seen)
	return string(data)
}

func ImportVPNProbeHints(raw string) {
	var seen map[string]int64
	if len(raw) > 16*1024 || json.Unmarshal([]byte(raw), &seen) != nil || len(seen) > maxProbeHints {
		return
	}
	h := &successfulProbes
	h.Lock()
	defer h.Unlock()
	now := time.Now().UnixMilli()
	h.expire(now)
	for k, stamp := range seen {
		if len(k) == 64 && stamp <= now && stamp > now-hintTTL.Milliseconds() {
			h.put(k, stamp)
		}
	}
}

type addressLookup func(context.Context, string, string) ([]netip.Addr, error)

func vpnAddresses(ctx context.Context, host string, lookup addressLookup) []netip.Addr {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip.Unmap()}
	}
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return nil
		}
		check, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		ips, err := lookup(check, "ip", host)
		cancel()
		if len(ips) > 0 {
			return successfulProbes.rank(host, ips)
		}
		var dnsErr *net.DNSError
		if attempt != 0 || !(errors.Is(err, context.DeadlineExceeded) || errors.As(err, &dnsErr) && (dnsErr.IsTimeout || dnsErr.IsTemporary) && !dnsErr.IsNotFound) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(150 * time.Millisecond):
		}
	}
	return nil
}

// Prefer a recently working address, then an alternate family if available.
// Bound retries even when a host has a large pool of addresses.
func (h *addressHints) rank(host string, ips []netip.Addr) []netip.Addr {
	var best netip.Addr
	var latest int64
	h.Lock()
	h.expire(time.Now().UnixMilli())
	for _, addr := range ips {
		addr = addr.Unmap()
		if !addr.IsValid() {
			continue
		}
		if t := h.seen[hintKey(host, addr)]; !best.IsValid() || t > latest {
			best, latest = addr, t
		}
	}
	h.Unlock()
	if !best.IsValid() {
		return nil
	}
	var other netip.Addr
	for _, addr := range ips {
		addr = addr.Unmap()
		if addr == best || !addr.IsValid() {
			continue
		}
		if addr.Is4() != best.Is4() {
			return []netip.Addr{best, addr}
		}
		if !other.IsValid() {
			other = addr
		}
	}
	if other.IsValid() {
		return []netip.Addr{best, other}
	}
	return []netip.Addr{best}
}
