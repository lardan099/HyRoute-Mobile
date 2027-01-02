package mobile

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/xtls/xray-core/app/observatory"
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
)

type serverGroupRoute struct {
	primary     []string
	fallback    string
	toleranceMS int64
}

type serverGroupSelector struct {
	serverGroupRoute
	ready    sync.Once
	ctx      context.Context
	mu       sync.Mutex
	current  string
	statuses []*observatory.OutboundStatus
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
	}
}

func (r *vpnFlowRouter) startGroupChecks(instance *core.Instance) {
	if len(r.groupChecks) == 0 {
		return
	}
	slots := make(chan struct{}, maxConcurrentGroupProbes)
	for _, group := range r.groupChecks {
		if group.needsProbes() {
			go group.monitor(instance, r.configuration.groupProbeURL, slots)
		}
	}
}

func (c *serverGroupSelector) needsProbes() bool {
	return len(c.primary) > 1 || (len(c.primary) == 1 && c.primary[0] != c.fallback)
}

func (c *serverGroupSelector) selectOutbound() string {
	if !c.needsProbes() {
		return c.fallback
	}
	c.ready.Do(c.awaitResults)
	c.mu.Lock()
	defer c.mu.Unlock()
	if tag := c.pickMeasured(c.statuses); tag != "" {
		return tag
	}
	return c.fallback
}

func (c *serverGroupSelector) monitor(instance *core.Instance, url string, slots chan struct{}) {
	for c.ctx.Err() == nil {
		var probes sync.WaitGroup
		for index, tag := range c.primary {
			// Queue work before spawning a goroutine, even for large groups.
			select {
			case slots <- struct{}{}:
			case <-c.ctx.Done():
				probes.Wait()
				return
			}
			probes.Go(func() {
				defer func() { <-slots }()
				ctx, cancel := context.WithTimeout(c.ctx, groupProbeTimeout)
				defer cancel()
				started := time.Now()
				status := vpnProbeHTTPStatus(ctx, instance, tag, url)
				c.mu.Lock()
				c.statuses[index] = &observatory.OutboundStatus{
					OutboundTag: tag, Alive: status == http.StatusNoContent, Delay: max(1, time.Since(started).Milliseconds()),
				}
				c.mu.Unlock()
			})
		}
		probes.Wait()
		timer := time.NewTimer(groupProbeInterval)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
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
