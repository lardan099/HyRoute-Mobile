package mobile

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"net/netip"
	"time"

	xnet "github.com/xtls/xray-core/common/net"
	"golang.org/x/net/dns/dnsmessage"
)

// Only an explicit single-profile diagnostic sends this fixed DNS query.
// The same isolated outbound carries HTTPS and UDP. No direct fallback.
func measureUDP(parent context.Context, dial probeDial, addr netip.AddrPort) (string, int64) {
	ctx, cancel := context.WithTimeout(parent, 2500*time.Millisecond)
	defer cancel()
	dest := xnet.UDPDestination(xnet.ParseAddress(addr.Addr().String()), xnet.Port(addr.Port()))
	conn, err := dial(ctx, dest)
	if err != nil {
		return probeFailureStatus(err), 0
	}
	// core.Dial virtual connections do not implement read deadlines.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		if stop() {
			_ = conn.Close()
		}
	}()
	var nonce [2]byte
	_, _ = rand.Read(nonce[:])
	id := binary.BigEndian.Uint16(nonce[:])
	question := dnsmessage.Question{Name: dnsmessage.MustNewName("."), Type: dnsmessage.TypeNS, Class: dnsmessage.ClassINET}
	query := dnsmessage.Message{Header: dnsmessage.Header{ID: id, RecursionDesired: true}, Questions: []dnsmessage.Question{question}}
	wire, err := query.Pack()
	if err != nil {
		return "configuration", 0
	}
	start := time.Now()
	if n, err := conn.Write(wire); err != nil || n != len(wire) {
		return "connection", 0
	}
	var data [2048]byte
	for {
		n, err := conn.Read(data[:])
		if ctx.Err() != nil {
			return "timeout", 0
		}
		if err != nil || n == 0 {
			return "connection", 0
		}
		var reply dnsmessage.Message
		if reply.Unpack(data[:n]) != nil || reply.ID != id || !reply.Response || reply.OpCode != 0 || len(reply.Questions) != 1 || reply.Questions[0] != question {
			continue
		}
		ms := max(1, time.Since(start).Milliseconds())
		if reply.RCode != dnsmessage.RCodeSuccess {
			return "dns_error", ms
		}
		return "ok", ms
	}
}
