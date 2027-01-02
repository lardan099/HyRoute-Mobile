package mobile

import (
	"context"
	"errors"
	"time"

	"github.com/xtls/xray-core/common/buf"
	xctx "github.com/xtls/xray-core/common/ctx"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/common/signal"
	"github.com/xtls/xray-core/common/task"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/features/policy"
	hy "github.com/xtls/xray-core/proxy/hysteria"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/hysteria"
)

// Only consider other measured routes through the same exit. Account for
// slower networks before treating lack of a reply as a suspected outage.
func (c *serverGroupSelector) alternative(tag string) (string, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var best string
	var delay int64
	wait := 450 * time.Millisecond
	for _, s := range c.statuses {
		if s == nil || !s.Alive {
			continue
		}
		if s.OutboundTag == tag {
			wait = max(220*time.Millisecond, min(2*time.Duration(s.Delay)*time.Millisecond, 950*time.Millisecond))
		} else if best == "" || s.Delay < delay {
			best, delay = s.OutboundTag, s.Delay
		}
	}
	if best == "" && c.reserveAlive && tag != c.fallback {
		best = c.fallback
	}
	return best, wait
}

type streamAttempt struct {
	conn xnet.Conn
	tag  string
	err  error
}

// Complete only the Hysteria CONNECT exchange. No application bytes are read
// until one stream has been accepted. The losing attempt is always closed.
func (p *chainOutbound) openStream(ctx context.Context, tag string, exit, target xnet.Destination) (xnet.Conn, error) {
	manager := p.instance.GetFeature(outbound.ManagerType()).(outbound.Manager)
	d, ok := manager.GetHandler(tag).(internet.Dialer)
	if !ok {
		return nil, errors.New("missing chain handler")
	}
	ctx = session.ContextWithOutbounds(ctx, []*session.Outbound{{Target: target, Tag: tag, Name: "hysteria", CanSpliceCopy: 3}})
	ctx = session.ContextWithContent(ctx, &session.Content{SkipDNSResolve: true})
	ctx = session.ContextWithInbound(ctx, &session.Inbound{Tag: p.group})
	conn, err := d.Dial(hysteria.ContextWithDatagram(ctx, false), exit)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	if err = hy.WriteTCPRequest(conn, target.NetAddr()); err == nil {
		var accepted bool
		accepted, _, err = hy.ReadTCPResponse(conn)
		if err == nil && !accepted {
			err = errors.New("chain destination refused")
		}
	}
	if !stop() {
		return nil, ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (p *chainOutbound) connectTCP(ctx context.Context, c *serverGroupSelector, target xnet.Destination) streamAttempt {
	tag := c.selectOutbound()
	other, wait := c.alternative(tag)
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	replies := make(chan streamAttempt)
	start := func(path string) {
		go func() {
			conn, err := p.openStream(ctx, path, c.endpoint, target)
			select {
			case replies <- streamAttempt{conn, path, err}:
			case <-ctx.Done():
				if conn != nil {
					_ = conn.Close()
				}
			}
		}()
	}
	start(tag)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	pending := 1
	for {
		select {
		case <-ctx.Done():
			return streamAttempt{err: ctx.Err()}
		case result := <-replies:
			pending--
			if result.err == nil && result.tag != tag {
				c.requestCheck(chainCheck{tag: tag})
			}
			if result.err == nil || pending == 0 && other == "" {
				return result
			}
			if pending != 0 {
				continue
			}
		case <-timer.C:
			if other == "" {
				continue
			}
		}
		start(other)
		pending++
		other = ""
	}
}

func (p *chainOutbound) forwardTCP(ctx context.Context, link *transport.Link, c *serverGroupSelector, target xnet.Destination) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	result := p.connectTCP(ctx, c, target)
	if result.err != nil {
		c.requestCheck(chainCheck{tag: result.tag})
		return result.err
	}
	conn := result.conn
	defer conn.Close()
	if p.network.traffic != nil && p.network.traffic.enabled.Load() {
		p.network.traffic.append(trafficEvent{Flow: uint32(xctx.IDFromContext(ctx)), Stage: "hop", Destination: target.String(), Profile: p.network.labels[result.tag]})
	}
	limits := p.instance.GetFeature(policy.ManagerType()).(policy.Manager).ForLevel(0).Timeouts
	timer := signal.CancelAfterInactivity(ctx, cancel, limits.ConnectionIdle)
	upload := func() error {
		defer timer.SetTimeout(limits.DownlinkOnly)
		return buf.Copy(link.Reader, buf.NewWriter(conn), buf.UpdateActivity(timer))
	}
	download := func() error {
		defer timer.SetTimeout(limits.UplinkOnly)
		var count buf.SizeCounter
		err := buf.Copy(buf.NewReader(conn), link.Writer, buf.UpdateActivity(timer), buf.CountSize(&count))
		if count.Size == 0 && ctx.Err() == nil {
			c.requestCheck(chainCheck{tag: result.tag})
		}
		return err
	}
	return task.Run(ctx, upload, task.OnSuccess(download, task.Close(link.Writer)))
}
