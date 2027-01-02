package mobile

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/routing"
	"github.com/xtls/xray-core/proxy"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/internet"
)

// Keep the app's UDP flow open while replacing the failed leg of a chain.
// Only subsequent packets use the replacement. Never replay application data.
type chainOutbound struct {
	proxy.Outbound
	network  *vpnConfiguration
	instance *core.Instance
	checks   map[string]*serverGroupSelector
	group    string
}

func (p *chainOutbound) Close() error { return common.Close(p.Outbound) }

type udpPath struct {
	tag     string
	failed  chan struct{}
	replies atomic.Uint64
}

// Called under the selector lock. A better latency measurement alone must not
// move established flows. Wait for a usable alternative if every path failed.
func (c *serverGroupSelector) moveFailedUDP() {
	if c.current == "" && !c.reserveAlive {
		return
	}
	for tag, path := range c.udpPaths {
		if c.verifyLive[tag] {
			close(path.failed)
			delete(c.udpPaths, tag)
		}
	}
}

func (c *serverGroupSelector) udpPath() *udpPath {
	c.ready.Do(c.awaitResults)
	c.mu.Lock()
	defer c.mu.Unlock()
	tag := c.pickMeasured(c.statuses)
	if tag == "" {
		tag = c.fallback
	}
	if c.udpPaths[tag] == nil {
		c.udpPaths[tag] = &udpPath{tag: tag, failed: make(chan struct{})}
	}
	return c.udpPaths[tag]
}

type chainPacket struct {
	data buf.MultiBuffer
	err  error
}

// Stop a blocked handoff when the path is retired. The owner closes the
// underlying link to interrupt any outstanding read.
func chainPackets(ctx context.Context, r buf.Reader) <-chan chainPacket {
	packets := make(chan chainPacket)
	go func() {
		for {
			data, err := r.ReadMultiBuffer()
			select {
			case packets <- chainPacket{data, err}:
			case <-ctx.Done():
				buf.ReleaseMulti(data)
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return packets
}

func (p *chainOutbound) Process(ctx context.Context, link *transport.Link, dialer internet.Dialer) error {
	obs := session.OutboundsFromContext(ctx)
	target := obs[len(obs)-1].Target
	group := p.checks[p.group]
	if target.Network == xnet.Network_TCP && group != nil && session.InboundFromContext(ctx) != nil {
		return p.forwardTCP(ctx, link, group, target)
	}
	if target.Network != xnet.Network_UDP || group == nil {
		return p.Outbound.Process(ctx, link, dialer)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(group.ctx, cancel)
	defer stop()
	up := chainPackets(ctx, link.Reader)
	dispatcher := p.instance.GetFeature(routing.DispatcherType()).(routing.Dispatcher)
	for ctx.Err() == nil {
		next, err := p.relay(ctx, dispatcher, target, group.udpPath(), up, link.Writer)
		if !next {
			return err
		}
	}
	return ctx.Err()
}

func (p *chainOutbound) relay(ctx context.Context, dispatcher routing.Dispatcher, target xnet.Destination, route *udpPath, up <-chan chainPacket, writer buf.Writer) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var inbound session.Inbound
	if original := session.InboundFromContext(ctx); original != nil {
		inbound = *original
	}
	inbound.Tag = p.group
	ctx = session.ContextWithInbound(ctx, &inbound)
	ctx = session.ContextWithOutbounds(ctx, []*session.Outbound{{}})
	ctx = session.ContextWithContent(ctx, &session.Content{SkipDNSResolve: true})
	ctx = session.SetForcedOutboundTagToContext(ctx, route.tag)
	path, err := dispatcher.Dispatch(ctx, target)
	if err != nil {
		return false, err
	}
	defer common.Interrupt(path.Reader)
	defer common.Interrupt(path.Writer)
	down := chainPackets(ctx, path.Reader)
	const responseWait = 120 * time.Millisecond
	timer := time.NewTimer(responseWait)
	defer timer.Stop()
	var check <-chan time.Time
	var pending int
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-route.failed:
			return true, nil
		case <-check:
			check = nil
			p.checks[p.group].requestCheck(chainCheck{tag: route.tag, udp: true})
		case pkt := <-up:
			if len(pkt.data) != 0 {
				// Don't start health checks for a lone ACK or a one-way packet.
				pending += len(pkt.data)
				large := pkt.data.Len() >= 1200
				if err := path.Writer.WriteMultiBuffer(pkt.data); err != nil {
					return false, err
				}
				if check == nil && (pending >= 2 || large || target.Port == 53) {
					timer.Reset(responseWait)
					check = timer.C
				}
			}
			if pkt.err != nil {
				return false, pkt.err
			}
		case pkt := <-down:
			if len(pkt.data) != 0 {
				check = nil
				pending = 0
				route.replies.Add(1)
				if err := writer.WriteMultiBuffer(pkt.data); err != nil {
					return false, err
				}
			}
			if pkt.err != nil {
				return false, pkt.err
			}
		}
	}
}
