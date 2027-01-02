package mobile

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/xtls/xray-core/app/observatory"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
)

// Allow the default three-second probe to report before routing initial flows.
const (
	initialGroupCheckTimeout = 3500 * time.Millisecond
	initialGroupProbeGrace   = 200 * time.Millisecond
	groupSwitchToleranceMS   = 50
	groupProbeInterval       = 30 * time.Second
	groupProbeTimeout        = 3 * time.Second
	maxConcurrentGroupProbes = 16
	chainRecheckInterval     = 8 * time.Second
	chainRetryMin            = 2 * time.Second
)

type serverGroupRoute struct {
	primary      []string
	fallback     string
	toleranceMS  int64
	chainExit    string
	hysteriaExit bool
	endpoint     xnet.Destination
	onDemand     bool
}

func (g serverGroupRoute) candidates() []string {
	if g.fallback != "" && !slices.Contains(g.primary, g.fallback) {
		return append(slices.Clone(g.primary), g.fallback)
	}
	return g.primary
}

type serverGroupSelector struct {
	serverGroupRoute
	ready        sync.Once
	ctx          context.Context
	mu           sync.Mutex
	current      string
	statuses     []*observatory.OutboundStatus
	activate     chan struct{}
	recheck      chan chainCheck
	reserveAlive bool
	verifyLive   map[string]bool
	udpPaths     map[string]*udpPath
}

func (r *vpnFlowRouter) prepareGroupChecks(ctx context.Context) {
	if len(r.configuration.groups) == 0 {
		return
	}
	groupContext, cancel := context.WithCancel(ctx)
	r.cancelGroups = cancel
	r.groupChecks = make(map[string]*serverGroupSelector, len(r.configuration.groups))
	for tag, group := range r.configuration.groups {
		r.groupChecks[tag] = &serverGroupSelector{
			serverGroupRoute: group,
			ctx:              groupContext,
			statuses:         make([]*observatory.OutboundStatus, len(group.primary)),
		}
		check := r.groupChecks[tag]
		if group.onDemand {
			check.activate = make(chan struct{})
		}
		if group.chainExit != "" {
			check.recheck = make(chan chainCheck, 1)
			check.verifyLive = make(map[string]bool)
			check.udpPaths = make(map[string]*udpPath)
			if r.journal != nil {
				r.journal.chainChecks[tag] = check
			}
		}
	}
}

func (r *vpnFlowRouter) startGroupChecks(instance *core.Instance) {
	if len(r.groupChecks) == 0 {
		return
	}
	limit := maxConcurrentGroupProbes
	if !r.configuration.plan.android {
		// Each isolated chain probe opens its own TLS and QUIC sessions
		// inside the memory-constrained Network Extension.
		limit = 4
	}
	slots := make(chan struct{}, limit)
	// A stalled batch must never queue recovery behind all remaining nodes.
	urgent := make(chan struct{}, 1)
	for _, group := range r.groupChecks {
		if group.needsProbes() {
			go group.monitor(instance, r.configuration.groupProbeURL, slots, urgent)
		}
	}
}

func (c serverGroupRoute) needsProbes() bool {
	return len(c.primary) > 1 || (len(c.primary) == 1 && c.primary[0] != c.fallback)
}

func (c *serverGroupSelector) selectOutbound() string {
	if !c.needsProbes() {
		return c.fallback
	}
	c.ready.Do(func() {
		if c.activate != nil {
			close(c.activate)
		}
		c.awaitResults()
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	if tag := c.pickMeasured(c.statuses); tag != "" {
		return tag
	}
	return c.fallback
}

func (c *serverGroupSelector) monitor(instance *core.Instance, url string, slots, urgent chan struct{}) {
	if c.activate != nil {
		select {
		case <-c.activate:
		case <-c.ctx.Done():
			return
		}
	}
	if c.chainExit != "" {
		c.monitorChain(instance, url, slots, urgent)
		return
	}
	for c.ctx.Err() == nil {
		c.probeRound(instance, url, slots, c.primary)
		timer := time.NewTimer(groupProbeInterval)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *serverGroupSelector) probeRound(instance *core.Instance, url string, slots chan struct{}, tags []string) {
	var probes sync.WaitGroup
	defer probes.Wait()
	for order := range tags {
		index := order
		// Probe a distinct reserve alongside the first primary, but keep
		// the original priority and indices when storing measurements.
		if len(tags) > len(c.primary) && order > 0 {
			if order == 1 {
				index = len(c.primary)
			} else {
				index--
			}
		}
		tag := tags[index]
		// Queue work before spawning a goroutine, even for large groups.
		select {
		case slots <- struct{}{}:
		case <-c.ctx.Done():
			return
		}
		probes.Go(func() {
			defer func() { <-slots }()
			ctx, cancel := context.WithTimeout(c.ctx, groupProbeTimeout)
			defer cancel()
			// A new QUIC connection can succeed while the one used by the
			// application is still stalled. Require that path to recover first.
			c.mu.Lock()
			live := c.verifyLive[tag]
			c.mu.Unlock()
			if c.chainExit != "" && !live {
				ctx = session.ContextWithInbound(ctx, &session.Inbound{Tag: "hyroute-chain-probe"})
			}
			started := time.Now()
			status := vpnProbeHTTPStatus(ctx, instance, tag, url)
			result := &observatory.OutboundStatus{
				OutboundTag: tag, Alive: status == http.StatusNoContent, Delay: max(1, time.Since(started).Milliseconds()),
			}
			c.mu.Lock()
			// A live failure may have been confirmed while this isolated
			// measurement was running. Don't put a stalled session back.
			if !live && c.verifyLive[tag] {
				c.mu.Unlock()
				return
			}
			if result.Alive && live {
				delete(c.verifyLive, tag)
			}
			if index < len(c.primary) {
				c.statuses[index] = result
			} else {
				c.reserveAlive = result.Alive
			}
			if result.Alive && len(c.verifyLive) != 0 {
				c.pickMeasured(c.statuses)
				c.moveFailedUDP()
			}
			c.mu.Unlock()
		})
	}
}

// A destination may reject a connection even when the chain works.
// Coalesce errors and verify the current path before switching.
type chainCheck struct {
	tag string
	udp bool
}

func (c *serverGroupSelector) requestCheck(check chainCheck) {
	select {
	case c.recheck <- check:
	default:
	}
}

func (c *serverGroupSelector) monitorChain(instance *core.Instance, url string, slots, urgent chan struct{}) {
	tags := c.candidates()
	retry := chainRetryMin
	first := true
	rescan := make(chan struct{}, 1)
	go c.watchChain(instance, url, urgent, rescan)
	for c.ctx.Err() == nil {
		c.probeRound(instance, url, slots, tags)
		c.mu.Lock()
		if first {
			// A partial first batch can start serving traffic early. Compare
			// all candidates once before enforcing the switch threshold.
			c.current = ""
			first = false
		}
		primary := c.pickMeasured(c.statuses)
		reserveAlive := c.reserveAlive
		c.moveFailedUDP()
		c.mu.Unlock()
		delay := groupProbeInterval
		if primary == "" {
			delay = retry
			retry = min(2*retry, groupProbeInterval)
			if reserveAlive {
				delay = min(delay, chainRecheckInterval)
			}
		} else {
			retry = chainRetryMin
		}
		select {
		case <-c.ctx.Done():
			return
		case <-rescan:
		case <-time.After(delay):
		}
	}
}

func (c *serverGroupSelector) watchChain(instance *core.Instance, url string, slots chan struct{}, rescan chan<- struct{}) {
	var lastCheck time.Time
	check := time.NewTicker(chainRecheckInterval)
	defer check.Stop()
	for {
		var failed chainCheck
		select {
		case <-c.ctx.Done():
			return
		case failed = <-c.recheck:
		case <-check.C:
		}
		c.mu.Lock()
		tag := c.current
		if tag == "" {
			tag = c.fallback
		}
		if failed.udp && c.udpPaths[failed.tag] != nil {
			// A stream can still use the previous entry after a latency switch.
			tag = failed.tag
		}
		path := c.udpPaths[tag]
		c.mu.Unlock()
		minimum := chainRetryMin
		if failed.udp {
			minimum = 300 * time.Millisecond
		}
		if (failed.tag != "" && failed.tag != tag) || time.Since(lastCheck) < minimum {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-c.ctx.Done():
			return
		}
		lastCheck = time.Now()
		timeout := groupProbeTimeout
		if failed.udp {
			if other, wait := c.alternative(tag); other != "" {
				timeout = wait
			}
		}
		var before uint64
		if path != nil {
			before = path.replies.Load()
		}
		ctx, cancel := context.WithTimeout(c.ctx, timeout)
		status := vpnProbeHTTPStatus(ctx, instance, tag, url)
		cancel()
		<-slots
		if status == http.StatusNoContent || (path != nil && path.replies.Load() != before) {
			continue
		}
		c.mu.Lock()
		c.verifyLive[tag] = true
		if i := slices.Index(c.primary, tag); i >= 0 {
			c.statuses[i] = nil
		} else {
			c.reserveAlive = false
		}
		c.pickMeasured(c.statuses)
		c.moveFailedUDP()
		c.mu.Unlock()
		select {
		case rescan <- struct{}{}:
		default:
		}
	}
}

func (c *serverGroupSelector) awaitResults() {
	ctx, cancel := context.WithTimeout(c.ctx, initialGroupCheckTimeout)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var graceEnds time.Time
	for {
		count := 0
		c.mu.Lock()
		for _, status := range c.statuses {
			if status != nil {
				count++
				if status.Alive && graceEnds.IsZero() {
					graceEnds = time.Now().Add(initialGroupProbeGrace)
				}
			}
		}
		c.mu.Unlock()
		if count == len(c.primary) || (!graceEnds.IsZero() && !time.Now().Before(graceEnds)) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *serverGroupSelector) pickMeasured(statuses []*observatory.OutboundStatus) string {
	var best, active *observatory.OutboundStatus
	bestOrder := len(c.primary)
	for order, status := range statuses {
		if status == nil || !status.Alive {
			continue
		}
		// monitor stores results in primary order. Avoid scanning the
		// entire group for each result on every new flow.
		if order >= len(c.primary) || c.primary[order] != status.OutboundTag {
			order = slices.Index(c.primary, status.OutboundTag)
			if order < 0 {
				continue
			}
		}
		if status.OutboundTag == c.current {
			active = status
		}
		if best == nil || status.Delay < best.Delay || (status.Delay == best.Delay && order < bestOrder) {
			best, bestOrder = status, order
		}
	}
	tolerance := c.toleranceMS
	if tolerance == 0 {
		tolerance = groupSwitchToleranceMS
	}
	switch {
	case best == nil:
		c.current = ""
	case active == nil || active.Delay-best.Delay > tolerance:
		c.current = best.OutboundTag
	}
	return c.current
}
