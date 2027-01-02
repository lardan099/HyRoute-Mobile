package mobile

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lardan099/hyroute-mobile/internal/vless"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
)

const chainRecentTraffic = time.Minute

type chainActivity struct {
	active      int
	lastUsed    time.Time
	lastChecked time.Time
	responses   *atomic.Uint64
}

func (a *chainActivity) recent(now time.Time) bool {
	return a.active > 0 || now.Sub(a.lastUsed) < chainRecentTraffic
}

type chainHealth struct {
	mu              sync.Mutex
	tags            map[string]*chainActivity
	current         string
	failures        int
	generation      uint64
	failedResponses uint64
}

func newChainHealth(outbounds []any) *chainHealth {
	h := &chainHealth{tags: make(map[string]*chainActivity)}
	for _, raw := range outbounds {
		out := raw.(map[string]any)
		stream, _ := out["streamSettings"].(map[string]any)
		socket, _ := stream["sockopt"].(map[string]any)
		if upstream, _ := socket["dialerProxy"].(string); upstream != "" {
			h.tags[out["tag"].(string)] = &chainActivity{responses: new(atomic.Uint64)}
		}
	}
	return h
}

func (h *chainHealth) use(tag string) (func(), *atomic.Uint64) {
	activity := h.tags[tag]
	if activity == nil {
		return nil, nil
	}
	h.mu.Lock()
	generation := h.generation
	activity.active++
	activity.lastUsed = time.Now()
	responses := activity.responses
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if generation == h.generation {
			activity.active--
			activity.lastUsed = time.Now()
		}
	}, responses
}

func (h *chainHealth) restart() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.generation++
	for _, activity := range h.tags {
		activity.active = 0
		activity.responses = new(atomic.Uint64)
	}
	h.failures, h.failedResponses = 0, 0
}

func (h *chainHealth) next() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if h.current != "" {
		if h.tags[h.current].recent(now) {
			return h.current
		}
		// A failed route may have been abandoned after a profile change.
		h.current, h.failures, h.failedResponses = "", 0, 0
	}
	var chosen string
	var lastChecked time.Time
	for tag, activity := range h.tags {
		if activity.recent(now) && (chosen == "" || activity.lastChecked.Before(lastChecked)) {
			chosen, lastChecked = tag, activity.lastChecked
		}
	}
	return chosen
}

func (h *chainHealth) responses(tag string) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.tags[tag].responses.Load()
}

func (h *chainHealth) result(tag string, reachable bool, before uint64) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	activity := h.tags[tag]
	activity.lastChecked = time.Now()
	responses := activity.responses.Load()
	// A real response between checks proves the route works even when both
	// health endpoints time out during the next check.
	if reachable || responses != before || (h.current == tag && responses != h.failedResponses) {
		h.current, h.failures = "", 0
		return "healthy"
	}
	if h.current != tag {
		h.failures = 0
	}
	h.current = tag
	h.failedResponses = responses
	h.failures++
	if h.failures >= 2 {
		return "restart"
	}
	return "failed"
}

type chainResponseWriter struct {
	buf.Writer
	responses *atomic.Uint64
}

func (w chainResponseWriter) WriteMultiBuffer(data buf.MultiBuffer) error {
	hasData := !data.IsEmpty()
	err := w.Writer.WriteMultiBuffer(data)
	if err == nil && hasData {
		w.responses.Add(1)
	}
	return err
}

func (w chainResponseWriter) Close() error { return common.Close(w.Writer) }
func (w chainResponseWriter) Interrupt()   { _ = common.Interrupt(w.Writer) }

// CheckChains performs an end-to-end check using the active chained outbound.
// It only checks routes used by real tunnel traffic and never falls back to direct.
func (s *VPNSession) CheckChains() string {
	return s.checkChains(5*time.Second, vless.ProbeURL, "https://www.cloudflare.com/cdn-cgi/trace")
}

func (s *VPNSession) checkChains(timeout time.Duration, destinations ...string) string {
	if s.health == nil || s.ctx.Err() != nil {
		return "idle"
	}
	tag := s.health.next()
	if tag == "" {
		return "idle"
	}
	before := s.health.responses(tag)
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	results := make(chan bool, len(destinations))
	for _, destination := range destinations {
		go func() { results <- probeChain(ctx, s.instance, tag, destination) }()
	}
	reachable := false
	for range destinations {
		select {
		case reachable = <-results:
		case <-ctx.Done():
		}
		if reachable || ctx.Err() != nil {
			break
		}
	}
	if s.ctx.Err() != nil {
		return "idle"
	}
	return s.health.result(tag, reachable, before)
}

func probeChain(ctx context.Context, active *core.Instance, tag, endpoint string) bool {
	// Any authenticated HTTPS response proves the chain transported traffic.
	return vpnProbeHTTPStatus(ctx, active, tag, endpoint) != 0
}

func vpnProbeHTTPStatus(ctx context.Context, active *core.Instance, tag, endpoint string) int {
	// net/http detaches the dial context from request cancellation. Keep
	// the original deadline for the complete tunnel probe and its sockets.
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
			dest, err := xnet.ParseDestination("tcp:" + address)
			if err != nil {
				return nil, err
			}
			return core.Dial(session.SetForcedOutboundTagToContext(probeCtx, tag), active, dest)
		},
	}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(request)
	if err != nil {
		return 0
	}
	_ = response.Body.Close()
	return response.StatusCode
}
