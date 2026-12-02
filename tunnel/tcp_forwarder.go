package tunnel

import (
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/xjasonlyu/tun2socks/v2/core/adapter"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// The stack's TCP forwarder replaces the one tun2socks installs. tun2socks
// completes the app's three-way handshake before the handler runs, so a flow
// whose upstream dial fails reaches the app as a connection that opens and
// immediately closes. Apps only fall back to another address (happy eyeballs,
// the next A record) when connect itself fails, so they would stay broken.
//
// Here the handler receives a lazyTCPConn instead: the handshake with the app
// is completed on the first Read, Write or deadline change, and a conn closed
// before that is answered with a RST. Handlers that dial before touching the
// conn therefore accept only once the upstream is reachable, and every early
// return (gates, dial failures) becomes a refused connect.

const (
	// maxTCPConnAttempts bounds SYNs being handled at once. A flow only
	// counts until its handshake is completed or refused, which now includes
	// the upstream dial (flowDialTimeout at most).
	maxTCPConnAttempts = 2 << 10

	tcpKeepaliveCount    = 9
	tcpKeepaliveIdle     = 60 * time.Second
	tcpKeepaliveInterval = 30 * time.Second
)

var errTCPFlowRefused = errors.New("tcp flow refused before handshake")

// gatedReadWriter blocks Read until open is closed, so no packet reaches the
// stack before Start has installed its own TCP forwarder.
type gatedReadWriter struct {
	io.ReadWriter
	open chan struct{}
}

func (g gatedReadWriter) Read(p []byte) (int, error) {
	<-g.open
	return g.ReadWriter.Read(p)
}

// installTCPForwarder replaces the stack's TCP handler with one that hands
// handle a lazyTCPConn. gVisor runs each request on its own goroutine, so a
// handler dialing upstream does not hold up other SYNs; retransmitted SYNs of
// a flow still being dialed are dropped by the forwarder's in-flight set.
func installTCPForwarder(s *stack.Stack, handle func(adapter.TCPConn)) {
	f := tcp.NewForwarder(s, 0, maxTCPConnAttempts, func(r *tcp.ForwarderRequest) {
		c := &lazyTCPConn{s: s, r: r, id: r.ID()}
		handle(c)
		// No-op once accepted; refuses a flow the handler never touched.
		c.refuse()
	})
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, f.HandlePacket)
}

// lazyTCPConn is an adapter.TCPConn whose handshake with the app is completed
// on first use. Close before that answers the SYN with a RST.
type lazyTCPConn struct {
	s  *stack.Stack
	r  *tcp.ForwarderRequest
	id stack.TransportEndpointID

	once sync.Once
	conn *gonet.TCPConn
	err  error
}

func (c *lazyTCPConn) accept() (*gonet.TCPConn, error) {
	c.once.Do(func() {
		var wq waiter.Queue
		ep, err := c.r.CreateEndpoint(&wq)
		if err != nil {
			c.r.Complete(true)
			c.err = errors.New(err.String())
			return
		}
		c.r.Complete(false)
		setTCPSocketOptions(c.s, ep)
		c.conn = gonet.NewTCPConn(&wq, ep)
	})
	return c.conn, c.err
}

func (c *lazyTCPConn) refuse() {
	c.once.Do(func() {
		c.r.Complete(true)
		c.err = errTCPFlowRefused
	})
}

func (c *lazyTCPConn) ID() *stack.TransportEndpointID { return &c.id }

func (c *lazyTCPConn) Read(b []byte) (int, error) {
	conn, err := c.accept()
	if err != nil {
		return 0, err
	}
	return conn.Read(b)
}

func (c *lazyTCPConn) Write(b []byte) (int, error) {
	conn, err := c.accept()
	if err != nil {
		return 0, err
	}
	return conn.Write(b)
}

func (c *lazyTCPConn) Close() error {
	c.refuse()
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

func (c *lazyTCPConn) CloseWrite() error {
	conn, err := c.accept()
	if err != nil {
		return err
	}
	return conn.CloseWrite()
}

func (c *lazyTCPConn) SetDeadline(t time.Time) error {
	conn, err := c.accept()
	if err != nil {
		return err
	}
	return conn.SetDeadline(t)
}

func (c *lazyTCPConn) SetReadDeadline(t time.Time) error {
	conn, err := c.accept()
	if err != nil {
		return err
	}
	return conn.SetReadDeadline(t)
}

func (c *lazyTCPConn) SetWriteDeadline(t time.Time) error {
	conn, err := c.accept()
	if err != nil {
		return err
	}
	return conn.SetWriteDeadline(t)
}

// LocalAddr is the app's destination; it does not complete the handshake.
func (c *lazyTCPConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IP(c.id.LocalAddress.AsSlice()), Port: int(c.id.LocalPort)}
}

// RemoteAddr is the app's socket; it does not complete the handshake.
func (c *lazyTCPConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IP(c.id.RemoteAddress.AsSlice()), Port: int(c.id.RemotePort)}
}

// setTCPSocketOptions applies the keepalive and buffer settings tun2socks
// gives its own accepted endpoints.
func setTCPSocketOptions(s *stack.Stack, ep tcpip.Endpoint) {
	ep.SocketOptions().SetKeepAlive(true)
	idle := tcpip.KeepaliveIdleOption(tcpKeepaliveIdle)
	_ = ep.SetSockOpt(&idle)
	interval := tcpip.KeepaliveIntervalOption(tcpKeepaliveInterval)
	_ = ep.SetSockOpt(&interval)
	_ = ep.SetSockOptInt(tcpip.KeepaliveCountOption, tcpKeepaliveCount)

	var ss tcpip.TCPSendBufferSizeRangeOption
	if err := s.TransportProtocolOption(header.TCPProtocolNumber, &ss); err == nil {
		ep.SocketOptions().SetSendBufferSize(int64(ss.Default), false)
	}
	var rs tcpip.TCPReceiveBufferSizeRangeOption
	if err := s.TransportProtocolOption(header.TCPProtocolNumber, &rs); err == nil {
		ep.SocketOptions().SetReceiveBufferSize(int64(rs.Default), false)
	}
}

var _ adapter.TCPConn = (*lazyTCPConn)(nil)
