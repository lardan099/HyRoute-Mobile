package mobile

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/xtls/xray-core/app/observatory"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/extension"
)

// Allow the default three-second probe to report before routing initial flows.
const (
	initialGroupCheckTimeout = 3500 * time.Millisecond
	initialGroupProbeGrace   = 200 * time.Millisecond
	groupSwitchToleranceMS   = 50
)

type serverGroupSelector struct {
	ready    sync.Once
	ctx      context.Context
	observer extension.Observatory
	primary  []string
	mu       sync.Mutex
	current  string
}

func (r *vpnFlowRouter) prepareGroupChecks(ctx context.Context) error {
	if len(r.configuration.initialGroupChecks) == 0 {
		return nil
	}
	return core.RequireFeatures(ctx, func(observer extension.Observatory) error {
		r.groupChecks = make(map[string]*serverGroupSelector, len(r.configuration.initialGroupChecks))
		for tag, primary := range r.configuration.initialGroupChecks {
			r.groupChecks[tag] = &serverGroupSelector{ctx: ctx, observer: observer, primary: primary}
		}
		return nil
	})
}

func (c *serverGroupSelector) selectPrimary() string {
	c.ready.Do(c.awaitResults)
	c.mu.Lock()
	defer c.mu.Unlock()
	statuses, ok := c.observation(c.ctx)
	if !ok {
		return ""
	}
	return c.pickMeasured(statuses)
}

func (c *serverGroupSelector) observation(ctx context.Context) ([]*observatory.OutboundStatus, bool) {
	report, err := c.observer.GetObservation(ctx)
	result, ok := report.(*observatory.ObservationResult)
	if err != nil || !ok {
		return nil, false
	}
	return result.Status, true
}

func (c *serverGroupSelector) awaitResults() {
	ctx, cancel := context.WithTimeout(c.ctx, initialGroupCheckTimeout)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var graceEnds time.Time
	for {
		statuses, ok := c.observation(ctx)
		if !ok {
			return
		}
		count := 0
		for _, status := range statuses {
			if slices.Contains(c.primary, status.OutboundTag) {
				count++
				if status.Alive && graceEnds.IsZero() {
					graceEnds = time.Now().Add(initialGroupProbeGrace)
				}
			}
		}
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
	for _, status := range statuses {
		order := slices.Index(c.primary, status.OutboundTag)
		if !status.Alive || order < 0 {
			continue
		}
		if status.OutboundTag == c.current {
			active = status
		}
		if best == nil || status.Delay < best.Delay || (status.Delay == best.Delay && order < bestOrder) {
			best, bestOrder = status, order
		}
	}
	switch {
	case best == nil:
		c.current = ""
	case active == nil || active.Delay-best.Delay > groupSwitchToleranceMS:
		c.current = best.OutboundTag
	}
	return c.current
}
