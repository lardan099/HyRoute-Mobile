// xraypatch prepares a local replacement for the pinned Xray module.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
)

const (
	modulePath   = "github.com/xtls/xray-core"
	version      = "v1.260327.1-0.20261031132019-a4a3dff5b20c"
	connSHA256   = "d14c8699bc3c749ee0d186faebc0c8ae1fe56813854bfefc2c4d777fb6258c72"
	visionSHA256 = "2fbb0ccef9d4a6d81139976494289b349c26e8468076a491d5f80481136a2b84"
	dialerSHA256 = "4cdd690de3d165ee11abb1423c69a59a1ba58e3fd712ebb0bec168550f41b7e5"
	hopSHA256    = "22290914121a630d441d07dc600d87bfda198e6d22837dc0b7dac9432c8932b2"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) != 2 {
		log.Fatal("usage: go run ./tools/xraypatch <output-directory>")
	}
	moduleDir, err := prepareModule(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(moduleDir)
}

func prepareModule(outputDir string) (string, error) {
	cmd := exec.Command("go", "mod", "download", "-json", modulePath)
	cmd.Stderr = os.Stderr
	download, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("download Xray: %w\n%s", err, download)
	}
	var module struct {
		Dir     string
		Version string
	}
	if err := json.Unmarshal(download, &module); err != nil {
		return "", err
	}
	if module.Version != version || module.Dir == "" {
		return "", fmt.Errorf("Xray patch requires %s, found %s in %q", version, module.Version, module.Dir)
	}

	connPath := filepath.Join("transport", "internet", "hysteria", "conn.go")
	source, err := os.ReadFile(filepath.Join(module.Dir, connPath))
	if err != nil {
		return "", err
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(source)); got != connSHA256 {
		return "", fmt.Errorf("unexpected Xray conn.go checksum %s", got)
	}

	// Keep the manager's closure check and session scan under the same lock.
	// The session flag is also read by Write, which does not hold that lock.
	for _, change := range [][2]string{
		{"\t\"sync\"\n", "\t\"sync\"\n\t\"sync/atomic\"\n"},
		{"\tmutex  sync.Mutex\n\tclosed bool\n", "\tmutex  sync.Mutex\n\tclosed atomic.Bool\n"},
		{"if c.closed {", "if c.closed.Load() {"},
		{"if !udpConn.closed {\n\t\tudpConn.closed = true", "if !udpConn.closed.Swap(true) {"},
		{
			"\tfor range ticker.C {\n\t\tif m.closed {\n\t\t\treturn\n\t\t}\n\n\t\tm.RLock()",
			"\tfor range ticker.C {\n\t\tm.RLock()\n\t\tif m.closed {\n\t\t\tm.RUnlock()\n\t\t\treturn\n\t\t}\n",
		},
	} {
		before := []byte(change[0])
		if bytes.Count(source, before) != 1 {
			return "", errors.New("Xray patch context must match exactly once")
		}
		source = bytes.Replace(source, before, []byte(change[1]), 1)
	}

	outputDir, err = filepath.Abs(outputDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return "", err
	}
	moduleDir, err := os.MkdirTemp(outputDir, "xray-core-")
	if err != nil {
		return "", err
	}
	if err := os.CopyFS(moduleDir, os.DirFS(module.Dir)); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(moduleDir, connPath), source, 0644); err != nil {
		return "", err
	}
	if err := patchVision(filepath.Join(moduleDir, "proxy", "proxy.go")); err != nil {
		return "", err
	}
	if err := patchHysteria(filepath.Join(moduleDir, "transport", "internet", "hysteria", "dialer.go")); err != nil {
		return "", err
	}
	if err := patchRemoteHop(filepath.Join(moduleDir, "transport", "internet", "finalmask", "udphop", "conn.go")); err != nil {
		return "", err
	}
	return moduleDir, nil
}

// For intervalRemote, keep the same direct socket across port changes. A successful
// UDP send is not proof that the peer responded.
func patchRemoteHop(path string) error {
	source, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(source)); got != hopSHA256 {
		return fmt.Errorf("unexpected Xray udphop checksum %s", got)
	}
	for _, change := range [][2]string{
		{"\t\"sync\"\n", "\t\"sync\"\n\t\"sync/atomic\"\n"},
		{"\tremotePorts []uint32", `	remotePorts []uint32
	pendingPort int
	replyPort int
	trialStarted time.Time
	triedAlternate bool
	quietPort int
	quietUntil time.Time`},
		{"\tclient := &udpHopConn{", `	// Xray's dialerProxy exposes a fixed UDP stream as 0.0.0.0:0.
	// Its WriteTo ignores the peer argument. Preserve the actual destination
	// chosen above so a new port can get its own stream via the same proxy.
	if c.Remote && !c.Local && len(remoteIPs) == 0 && len(remotePorts) > 1 &&
		addr.Port == 0 && addr.IP.IsUnspecified() && dest.Address.Family().IsIP() {
		addr = &net.UDPAddr{IP: dest.Address.IP(), Port: int(dest.Port)}
		cur = &proxyPortConn{PacketConn: cur, peer: addr}
	}
	client := &udpHopConn{`},
		{"\toldIP := c.addr.IP", `	if c.remote && !c.local && len(c.remoteIPs) == 0 && len(c.remotePorts) != 0 {
		c.pendingPort = c.anotherPort(time.Now())
		return
	}
	oldIP := c.addr.IP`},
		{"\t\t\tvar netErr net.Error", `			if stream, ok := conn.(*proxyPortConn); ok && stream.retired.Load() {
				return
			}
			var netErr net.Error`},
		{"\t\treturn n, packet.addr, packet.err", `		if n > 0 && packet.err == nil && c.remote && !c.local && len(c.remoteIPs) == 0 {
			// A UDP source is only a liveness hint. Never learn a destination
			// from a packet or treat it as QUIC authentication.
			if from, ok := packet.addr.(*net.UDPAddr); ok && from != nil {
				c.mu.Lock()
				if from.Port == c.addr.Port && from.IP.Equal(c.addr.IP) && from.Zone == c.addr.Zone {
					c.replyPort = c.addr.Port
					c.trialStarted = time.Time{}
				}
				c.mu.Unlock()
			}
		}
		return n, packet.addr, packet.err`},
		{"func (c *udpHopConn) WriteTo(", `type proxyPortConn struct {
	net.PacketConn
	peer *net.UDPAddr
	retired atomic.Bool
}

func (s *proxyPortConn) Close() error {
	s.retired.Store(true)
	return s.PacketConn.Close()
}

func (s *proxyPortConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, _, err := s.PacketConn.ReadFrom(p)
	return n, s.peer, err
}

// Keep the previous stream for delayed replies and rollback. Never open
// a direct socket, and never retry a partially written datagram.
func (c *udpHopConn) writePort(p []byte, next *net.UDPAddr) (int, error) {
	if _, fixed := c.cur.(*proxyPortConn); !fixed {
		return c.cur.WriteTo(p, next)
	}
	candidate, _ := c.pre.(*proxyPortConn)
	reuse := candidate != nil && candidate.peer.Port == next.Port && c.replyPort == next.Port
	if !reuse {
		conn, err := c.dialer.DialUDP(net.UDPDestination(net.IPAddress(next.IP), net.Port(next.Port)))
		if err != nil {
			return 0, err
		}
		candidate = &proxyPortConn{PacketConn: conn.(*net.PacketConnWrapper).PacketConn, peer: next}
		candidate.SetDeadline(c.deadline)
		candidate.SetReadDeadline(c.readDeadline)
		candidate.SetWriteDeadline(c.writeDeadline)
	}
	n, err := candidate.WriteTo(p, next)
	if err != nil || n != len(p) {
		if reuse {
			c.pre = nil
		}
		_ = candidate.Close()
		return n, err
	}
	if !reuse {
		if c.pre != nil {
			_ = c.pre.Close()
		}
		c.wg.Add(1)
		go c.recv(candidate)
	}
	c.pre, c.cur = c.cur, candidate
	return n, nil
}

// Caller holds mu. Consider only ports in the configured pool.
func (c *udpHopConn) anotherPort(now time.Time) int {
	start := mrand.Intn(len(c.remotePorts))
	for i := range c.remotePorts {
		port := int(c.remotePorts[(start+i)%len(c.remotePorts)])
		if port != c.addr.Port && (port != c.quietPort || !now.Before(c.quietUntil)) {
			return port
		}
	}
	return 0
}

func (c *udpHopConn) WriteTo(`},
		{`	c.mu.RLock()
	defer c.mu.RUnlock()
	_, err = c.cur.WriteTo(p, c.addr)`, `	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed() {
		return 0, io.ErrClosedPipe
	}
	if c.remote && !c.local && len(c.remoteIPs) == 0 && len(c.remotePorts) > 1 && c.replyPort != c.addr.Port {
		now := time.Now()
		switch {
		case c.trialStarted.IsZero():
			c.trialStarted = now
		case c.replyPort != 0 && now.Sub(c.trialStarted) >= 1500*time.Millisecond:
			// Change the destination of the next write, never replay data.
			c.quietPort, c.quietUntil = c.addr.Port, now.Add(30*time.Second)
			c.pendingPort = c.replyPort
		case c.replyPort == 0 && !c.triedAlternate && now.Sub(c.trialStarted) >= time.Second:
			// The initial random port may itself be silent. Allow one early
			// alternative before the ordinary hopping interval.
			c.triedAlternate = true
			c.pendingPort = c.anotherPort(now)
		}
	}
	if port := c.pendingPort; port != 0 {
		c.pendingPort = 0
		if port != c.addr.Port {
			next := *c.addr
			next.Port = port
			n, err = c.writePort(p, &next)
			if err == nil && n == len(p) {
				c.addr = &next
				c.trialStarted = time.Now()
				return n, nil
			}
			// A partial send must never be replayed.
			if n != 0 {
				if err == nil {
					err = io.ErrShortWrite
				}
				return n, err
			}
		}
	}
	_, err = c.cur.WriteTo(p, c.addr)`},
	} {
		if bytes.Count(source, []byte(change[0])) != 1 {
			return errors.New("Xray udphop patch context must match exactly once")
		}
		source = bytes.Replace(source, []byte(change[0]), []byte(change[1]), 1)
	}
	return os.WriteFile(path, source, 0644)
}

// Xray has no JSON setting for QUIC's initial packet size. On paths with a
// 1280-byte MTU, leave room for IPv6, UDP and the eight-byte obfuscation salt.
func patchHysteria(path string) error {
	source, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(source)); got != dialerSHA256 {
		return fmt.Errorf("unexpected Xray Hysteria dialer checksum %s", got)
	}
	before := []byte("\tif quicParams.InitStreamReceiveWindow == 0 {")
	if bytes.Count(source, before) != 1 {
		return errors.New("Xray Hysteria patch context must match exactly once")
	}
	insert := []byte(`	if quicParams.DisableChromeParrot && quicParams.DisablePathMtuDiscovery {
		quicConfig.InitialPacketSize = 1200
		quicConfig.OmitMaxDatagramFrameSize = false
	}
`)
	source = bytes.Replace(source, before, append(insert, before...), 1)
	// A full-chain comparison must not keep one live QUIC session per
	// candidate, or close the session carrying the user's traffic.
	for _, change := range [][2]string{
		{`"github.com/xtls/xray-core/common/net/cnc"`, `"github.com/xtls/xray-core/common/net/cnc"
	"github.com/xtls/xray-core/common/session"`},
		{"\tinitmanager.Do(func() {", `	if inbound := session.InboundFromContext(ctx); inbound != nil && inbound.Tag == "hyroute-chain-probe" && !datagram {
		probe := &client{
			lock: make(chan struct{}, 1), instance: core.FromContext(ctx), dest: dest,
			config: streamSettings.ProtocolSettings.(*Config),
			tlsConfig: tlsConfig.GetTLSConfig(tls.WithDestination(dest)),
			socketConfig: streamSettings.SocketSettings, finalMask: streamSettings.FinalMask,
			quicParams: streamSettings.QuicParams,
		}
		context.AfterFunc(ctx, func() { probe.clean(true) })
		return probe.tcp(ctx)
	}

	initmanager.Do(func() {`},
		// A virtual UDP stream cannot interrupt ReadFrom via SetReadDeadline.
		{"\tc.tr.Close()\n\tc.pktConn.Close()", "\tc.pktConn.Close()\n\tc.tr.Close()"},
		{"\t\t_ = tr.Close()\n\t\t_ = pktConn.Close()", "\t\t_ = pktConn.Close()\n\t\t_ = tr.Close()"},
	} {
		if !bytes.Contains(source, []byte(change[0])) {
			return errors.New("Xray Hysteria probe patch context missing")
		}
		source = bytes.ReplaceAll(source, []byte(change[0]), []byte(change[1]))
	}
	return os.WriteFile(path, source, 0644)
}

// Vision inspects packets from both directions using the same TLS detector.
// Serialize detection and the padding decisions based on it per connection.
// Neither the socket read nor the downstream write may run under this lock.
func patchVision(path string) error {
	source, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(source)); got != visionSHA256 {
		return fmt.Errorf("unexpected Xray proxy.go checksum %s", got)
	}
	for _, change := range [][2]string{
		{"\t\"strconv\"\n", "\t\"strconv\"\n\t\"sync\"\n"},
		{"type TrafficState struct {\n", "type TrafficState struct {\n\tfilterMu sync.Mutex\n"},
		{"\tif *withinPaddingBuffers || w.trafficState.NumberOfPacketToFilter > 0 {",
			"\tw.trafficState.filterMu.Lock()\n\tif *withinPaddingBuffers || w.trafficState.NumberOfPacketToFilter > 0 {"},
		{"\t\tXtlsFilterTls(buffer, w.trafficState, w.ctx)\n\t}",
			"\t\tXtlsFilterTls(buffer, w.trafficState, w.ctx)\n\t}\n\tw.trafficState.filterMu.Unlock()"},
		{"\tif w.trafficState.NumberOfPacketToFilter > 0 {\n\t\tXtlsFilterTls(mb,",
			"\tw.trafficState.filterMu.Lock()\n\tif w.trafficState.NumberOfPacketToFilter > 0 {\n\t\tXtlsFilterTls(mb,"},
		{"\tif err := w.Writer.WriteMultiBuffer(mb); err != nil {",
			"\tw.trafficState.filterMu.Unlock()\n\tif err := w.Writer.WriteMultiBuffer(mb); err != nil {"},
	} {
		before := []byte(change[0])
		if bytes.Count(source, before) != 1 {
			return errors.New("Xray Vision patch context must match exactly once")
		}
		source = bytes.Replace(source, before, []byte(change[1]), 1)
	}
	return os.WriteFile(path, source, 0644)
}
