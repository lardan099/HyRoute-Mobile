package main

import (
	"errors"
	"net"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport/internet/finalmask"
	"github.com/xtls/xray-core/transport/internet/finalmask/udphop"
)

type hopSocket struct {
	net.PacketConn
	closed  chan struct{}
	replies chan *net.UDPAddr
	ports   []int
	partial bool
}

func (s *hopSocket) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case <-s.closed:
		return 0, nil, net.ErrClosed
	case peer := <-s.replies:
		return copy(p, "reply"), peer, nil
	}
}

func (s *hopSocket) Close() error { close(s.closed); return nil }

func (s *hopSocket) SetDeadline(time.Time) error      { return nil }
func (s *hopSocket) SetReadDeadline(time.Time) error  { return nil }
func (s *hopSocket) SetWriteDeadline(time.Time) error { return nil }

func TestRemoteHopProxyStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := &udphop.Config{Remote: true, RemotePorts: []uint32{10001, 10001}, IntervalMin: 5, IntervalMax: 5}
		dest := xnet.UDPDestination(xnet.ParseAddress("127.0.0.1"), 10001)
		var streams []*hopSocket
		conn, err := udphop.NewUDPHopConn(cfg, &dest, &finalmask.Dialer{DialUDP: func(d xnet.Destination) (xnet.Conn, error) {
			s := &hopSocket{closed: make(chan struct{}), replies: make(chan *net.UDPAddr)}
			streams = append(streams, s)
			if d.Address != dest.Address || int(d.Port) != 9999+2*len(streams) {
				t.Fatalf("unexpected proxy dial %v", d)
			}
			return &xnet.PacketConnWrapper{PacketConn: s, Dest: &net.UDPAddr{IP: net.IPv4zero}}, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, ok := reflect.TypeOf(conn).Elem().FieldByName("trialStarted"); !ok {
			t.Skip("requires generated Xray replacement")
		}
		send := func() {
			t.Helper()
			if _, err := conn.WriteTo([]byte("test"), nil); err != nil {
				t.Fatal(err)
			}
		}
		confirm := func(index, port int) {
			t.Helper()
			streams[index].replies <- &net.UDPAddr{IP: net.IPv4zero}
			_, addr, err := conn.ReadFrom(make([]byte, 16))
			if err != nil || addr.(*net.UDPAddr).Port != port {
				t.Fatalf("unexpected proxy reply %v, %v", addr, err)
			}
		}
		hop := func(port uint32) {
			synctest.Wait()
			cfg.RemotePorts[0], cfg.RemotePorts[1] = port, port
			time.Sleep(5 * time.Second)
			synctest.Wait()
			send()
		}
		send()
		confirm(0, 10001)
		hop(10003)
		confirm(0, 10001) // Late reply must not confirm the new stream.
		time.Sleep(1500 * time.Millisecond)
		send()
		if len(streams) != 2 || !slices.Equal(streams[0].ports, []int{10001, 10001}) || !slices.Equal(streams[1].ports, []int{10003}) {
			t.Fatal("expected rollback over the original proxy stream")
		}
		hop(10005)
		confirm(2, 10005)
		select {
		case <-streams[1].closed:
		default:
			t.Fatal("abandoned proxy stream still open")
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		for _, s := range streams {
			select {
			case <-s.closed:
			default:
				t.Fatal("proxy stream leaked on close")
			}
		}
		if _, err := conn.WriteTo([]byte("closed"), nil); err == nil {
			t.Fatal("accepted packet after close")
		}
	})
}

func TestRemoteHopSilentDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &hopSocket{closed: make(chan struct{}), replies: make(chan *net.UDPAddr)}
		cfg := &udphop.Config{Remote: true, RemotePorts: []uint32{10001, 10003}, IntervalMin: 5, IntervalMax: 5}
		dest := xnet.UDPDestination(xnet.ParseAddress("127.0.0.1"), 10001)
		conn, err := udphop.NewUDPHopConn(cfg, &dest, &finalmask.Dialer{DialUDP: func(d xnet.Destination) (xnet.Conn, error) {
			return &xnet.PacketConnWrapper{PacketConn: s, Dest: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(d.Port)}}, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, ok := reflect.TypeOf(conn).Elem().FieldByName("trialStarted"); !ok {
			t.Skip("requires generated Xray replacement")
		}
		send := func(want int) {
			t.Helper()
			before := len(s.ports)
			if n, err := conn.WriteTo([]byte("unique"), nil); n != 6 || err != nil || len(s.ports) != before+1 || s.ports[before] != want {
				t.Fatalf("want exactly one write to %d, got %v, %v", want, s.ports, err)
			}
		}
		reply := func(ip byte, port int) {
			t.Helper()
			s.replies <- &net.UDPAddr{IP: net.IPv4(127, 0, 0, ip), Port: port}
			if _, _, err := conn.ReadFrom(make([]byte, 16)); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		a := int(dest.Port)
		b := 10001 + 10003 - a
		send(a)
		reply(1, a)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		send(b)
		reply(1, a) // late packet from the previous port
		reply(2, b) // a different host cannot confirm a port
		time.Sleep(1499 * time.Millisecond)
		send(b)
		time.Sleep(time.Millisecond)
		send(a)
		reply(1, a)
		for range 6 {
			time.Sleep(5 * time.Second)
			synctest.Wait()
			send(a)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		send(b)
		reply(1, b)
		time.Sleep(2 * time.Second)
		send(b)
	})
}

func (s *hopSocket) WriteTo(p []byte, addr net.Addr) (int, error) {
	port := addr.(*net.UDPAddr).Port
	s.ports = append(s.ports, port)
	if port == 10002 {
		if s.partial {
			return 1, errors.New("short")
		}
		return 0, errors.New("unavailable")
	}
	return len(p), nil
}

func TestRemoteHopKeepsSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &hopSocket{closed: make(chan struct{})}
		cfg := &udphop.Config{Remote: true, RemotePorts: []uint32{10001}, IntervalMin: 5, IntervalMax: 5}
		dest := xnet.UDPDestination(xnet.ParseAddress("127.0.0.1"), 10001)
		dials := 0
		conn, err := udphop.NewUDPHopConn(cfg, &dest, &finalmask.Dialer{DialUDP: func(xnet.Destination) (xnet.Conn, error) {
			dials++
			return &xnet.PacketConnWrapper{PacketConn: s, Dest: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10001}}, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, ok := reflect.TypeOf(conn).Elem().FieldByName("pendingPort"); !ok {
			t.Skip("requires generated Xray replacement")
		}
		hop := func(port uint32) {
			synctest.Wait()
			cfg.RemotePorts[0] = port
			time.Sleep(5 * time.Second)
			synctest.Wait()
		}
		send := func() error { _, err := conn.WriteTo([]byte("test"), nil); return err }
		hop(10002)
		if send() != nil || send() != nil || !slices.Equal(s.ports, []int{10002, 10001, 10001}) {
			t.Fatalf("rollback: %v", s.ports)
		}
		hop(10003)
		if send() != nil || send() != nil || !slices.Equal(s.ports[3:], []int{10003, 10003}) {
			t.Fatalf("commit: %v", s.ports)
		}
		hop(10002)
		s.partial = true
		if send() == nil || send() != nil || dials != 1 || !slices.Equal(s.ports[5:], []int{10002, 10003}) {
			t.Fatalf("partial send: %v dials=%d", s.ports, dials)
		}
	})
}
