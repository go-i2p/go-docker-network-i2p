package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-i2p/go-docker-network-i2p/pkg/i2p"
)

// SOCKSProxy implements a SOCKS5 proxy that routes traffic through I2P tunnels.
//
// The proxy accepts SOCKS5 connections from containers and establishes
// corresponding I2P client tunnels for outbound connectivity.
type SOCKSProxy struct {
	// listenAddr is the address where the SOCKS proxy listens
	listenAddr string
	// tunnelManager manages I2P tunnels for proxy connections
	tunnelManager *i2p.TunnelManager
	// trafficFilter provides traffic filtering and monitoring
	trafficFilter *TrafficFilter
	// listener is the TCP listener for SOCKS connections
	listener net.Listener
	// ctx is the context for proxy operation
	ctx context.Context
	// cancel cancels the proxy context
	cancel context.CancelFunc
	// connCounter assigns a unique id to each accepted connection so per-connection
	// I2P tunnels get unique names (F-04).
	connCounter uint64
}

// NewSOCKSProxy creates a new SOCKS5 proxy that routes traffic through I2P.
//
// The proxy will listen on the specified address and use the tunnel manager
// to create I2P client tunnels for outbound connections.
func NewSOCKSProxy(listenAddr string, tunnelManager *i2p.TunnelManager) *SOCKSProxy {
	ctx, cancel := context.WithCancel(context.Background())

	return &SOCKSProxy{
		listenAddr:    listenAddr,
		tunnelManager: tunnelManager,
		trafficFilter: NewTrafficFilter(DefaultFilterConfig()),
		ctx:           ctx,
		cancel:        cancel,
	}
}

// Start begins accepting SOCKS5 connections and processing them.
//
// This method blocks until the proxy is stopped or an error occurs.
// It should be run in a goroutine for non-blocking operation.
func (s *SOCKSProxy) Start() error {
	listener, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", s.listenAddr, err)
	}

	s.listener = listener

	for {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		default:
		}

		// Set accept timeout to allow checking context cancellation
		listener.(*net.TCPListener).SetDeadline(time.Now().Add(time.Second))

		conn, err := listener.Accept()
		if err != nil {
			// Check if this is a timeout (normal during shutdown)
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			return fmt.Errorf("failed to accept connection: %w", err)
		}

		// Handle connection in goroutine
		go s.handleConnection(conn)
	}
}

// Stop gracefully shuts down the SOCKS proxy.
//
// This method closes the listener and cancels all active connections.
func (s *SOCKSProxy) Stop() error {
	s.cancel()

	if s.listener != nil {
		return s.listener.Close()
	}

	return nil
}

// handleConnection processes a single SOCKS5 connection.
//
// This method implements the SOCKS5 protocol handshake and establishes
// the I2P tunnel for the requested destination.
func (s *SOCKSProxy) handleConnection(conn net.Conn) {
	defer conn.Close()

	// Set connection timeout
	conn.SetDeadline(time.Now().Add(30 * time.Second))

	// SOCKS5 handshake
	if err := s.performSOCKS5Handshake(conn); err != nil {
		return
	}

	// Parse SOCKS5 request
	target, err := s.parseSOCKS5Request(conn)
	if err != nil {
		s.sendSOCKS5Error(conn, 0x01) // General SOCKS server failure
		return
	}

	// Check if connection should be allowed using traffic filter
	allowed, _ := s.trafficFilter.ShouldAllowConnection(target, "tcp")
	if !allowed {
		s.sendSOCKS5Error(conn, 0x02) // Connection not allowed by ruleset
		return
	}

	// Establish I2P connection
	connID := atomic.AddUint64(&s.connCounter, 1)
	i2pConn, cleanupTunnel, err := s.connectToI2P(target, connID)
	if err != nil {
		s.sendSOCKS5Error(conn, 0x04) // Host unreachable
		return
	}
	defer i2pConn.Close()
	// Destroy the per-connection tunnel when the connection ends so tunnels do
	// not accumulate in the shared TunnelManager (F-04).
	defer cleanupTunnel()

	// Send success response
	if err := s.sendSOCKS5Success(conn); err != nil {
		return
	}

	// Clear the handshake deadline before relaying. The 30s deadline set at the
	// start of handleConnection only bounds the SOCKS handshake; leaving it in
	// place would tear down any I2P session that stays open longer than 30s
	// during the (potentially long-lived) bidirectional relay below (F-05).
	conn.SetDeadline(time.Time{})

	// Get client address for logging
	clientAddr := conn.RemoteAddr().String()

	// Relay traffic between SOCKS client and I2P connection
	bytesTransferred := s.relayTraffic(conn, i2pConn)

	// Log the completed connection
	s.trafficFilter.LogConnection(clientAddr, target, "tcp", bytesTransferred)
}

// performSOCKS5Handshake handles the SOCKS5 authentication handshake.
//
// This implementation only supports "no authentication" method.
func (s *SOCKSProxy) performSOCKS5Handshake(conn net.Conn) error {
	// Read client greeting
	buf := make([]byte, 256)
	n, err := conn.Read(buf)
	if err != nil || n < 3 {
		return fmt.Errorf("failed to read SOCKS5 greeting")
	}

	// Check SOCKS version
	if buf[0] != 0x05 {
		return fmt.Errorf("unsupported SOCKS version: %d", buf[0])
	}

	// Check for "no authentication" method
	nMethods := int(buf[1])
	if nMethods == 0 || n < 2+nMethods {
		return fmt.Errorf("invalid SOCKS5 greeting")
	}

	supportsNoAuth := false
	for i := 0; i < nMethods; i++ {
		if buf[2+i] == 0x00 { // No authentication
			supportsNoAuth = true
			break
		}
	}

	if !supportsNoAuth {
		// Send "no acceptable methods"
		conn.Write([]byte{0x05, 0xFF})
		return fmt.Errorf("client does not support no-auth method")
	}

	// Send "no authentication" response
	_, err = conn.Write([]byte{0x05, 0x00})
	return err
}

// parseSOCKS5Request parses the SOCKS5 connection request.
//
// Returns the target address in "host:port" format.
func (s *SOCKSProxy) parseSOCKS5Request(conn net.Conn) (string, error) {
	buf := make([]byte, 256)
	n, err := conn.Read(buf)
	if err != nil || n < 7 {
		return "", fmt.Errorf("failed to read SOCKS5 request")
	}

	// Check SOCKS version and command
	if buf[0] != 0x05 {
		return "", fmt.Errorf("invalid SOCKS version")
	}
	if buf[1] != 0x01 { // CONNECT command
		return "", fmt.Errorf("unsupported SOCKS command: %d", buf[1])
	}

	// Parse address
	addrType := buf[3]
	var host string
	var port uint16

	switch addrType {
	case 0x01: // IPv4
		if n < 10 {
			return "", fmt.Errorf("invalid IPv4 address length")
		}
		host = fmt.Sprintf("%d.%d.%d.%d", buf[4], buf[5], buf[6], buf[7])
		port = uint16(buf[8])<<8 | uint16(buf[9])

	case 0x03: // Domain name
		if n < 5 {
			return "", fmt.Errorf("invalid domain name length")
		}
		domainLen := int(buf[4])
		if n < 7+domainLen {
			return "", fmt.Errorf("incomplete domain name")
		}
		host = string(buf[5 : 5+domainLen])
		port = uint16(buf[5+domainLen])<<8 | uint16(buf[6+domainLen])

	case 0x04: // IPv6
		return "", fmt.Errorf("IPv6 not supported")

	default:
		return "", fmt.Errorf("unsupported address type: %d", addrType)
	}

	return fmt.Sprintf("%s:%d", host, port), nil
}

// isI2PDestination checks if the target address is an I2P destination.
//
// I2P destinations end with .i2p or are base32/base64 encoded addresses.
func (s *SOCKSProxy) isI2PDestination(target string) bool {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		return false
	}

	// Check for .i2p domain
	if strings.HasSuffix(host, ".i2p") {
		return true
	}

	// Check for base32 I2P address (52 characters ending in .b32.i2p)
	if strings.HasSuffix(host, ".b32.i2p") && len(host) == 60 {
		return true
	}

	// Could add more I2P destination format checks here
	return false
}

// connectToI2P establishes a connection to an I2P destination.
//
// This method creates an I2P client tunnel and dials the destination
// directly through the SAM streaming session.
func (s *SOCKSProxy) connectToI2P(target string, connID uint64) (net.Conn, func(), error) {
	noop := func() {}

	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return nil, noop, fmt.Errorf("invalid target format: %w", err)
	}

	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, noop, fmt.Errorf("invalid port: %w", err)
	}

	// Create I2P client tunnel configuration. The name is unique per connection
	// (connID) so concurrent/repeat connections to the same destination do not
	// collide on the shared TunnelManager's name-keyed map (F-04).
	tunnelConfig := &i2p.TunnelConfig{
		Name:        fmt.Sprintf("client-%s-%d-%d", host, port, connID),
		ContainerID: "proxy-session",
		Type:        i2p.TunnelTypeClient,
		LocalHost:   "127.0.0.1",
		LocalPort:   0, // System-assigned; we dial via SAM directly
		Destination: host,
		Options:     i2p.DefaultTunnelOptions(),
	}

	// Create tunnel
	tunnel, err := s.tunnelManager.CreateTunnel(tunnelConfig)
	if err != nil {
		return nil, noop, fmt.Errorf("failed to create I2P tunnel: %w", err)
	}

	// Dial the destination directly through the SAM stream session
	conn, err := tunnel.Dial(host)
	if err != nil {
		s.tunnelManager.DestroyTunnel(tunnel.GetConfig().Name)
		return nil, noop, fmt.Errorf("failed to connect through I2P tunnel: %w", err)
	}

	// Return a cleanup func that destroys the tunnel when the connection ends,
	// preventing tunnels from accumulating in the shared TunnelManager (F-04).
	cleanup := func() {
		// Tunnel may already be gone (e.g. manager torn down); ignore the error.
		_ = s.tunnelManager.DestroyTunnel(tunnel.GetConfig().Name)
	}

	return conn, cleanup, nil
}

// sendSOCKS5Error sends a SOCKS5 error response.
func (s *SOCKSProxy) sendSOCKS5Error(conn net.Conn, errorCode byte) {
	response := []byte{0x05, errorCode, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	conn.Write(response)
}

// sendSOCKS5Success sends a SOCKS5 success response.
func (s *SOCKSProxy) sendSOCKS5Success(conn net.Conn) error {
	response := []byte{0x05, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	_, err := conn.Write(response)
	return err
}

// relayTraffic copies data between the SOCKS client and I2P connection.
// Returns the total number of bytes transferred in both directions.
func (s *SOCKSProxy) relayTraffic(client, i2p net.Conn) int64 {
	done := make(chan int64, 2)

	// Copy from client to I2P
	go func() {
		bytes, _ := io.Copy(i2p, client)
		done <- bytes
	}()

	// Copy from I2P to client
	go func() {
		bytes, _ := io.Copy(client, i2p)
		done <- bytes
	}()

	// Wait for both directions to complete and sum bytes
	bytes1 := <-done
	bytes2 := <-done
	return bytes1 + bytes2
}

// GetTrafficFilter returns the traffic filter used by this proxy.
func (s *SOCKSProxy) GetTrafficFilter() *TrafficFilter {
	return s.trafficFilter
}

// SetTrafficFilter sets a custom traffic filter for this proxy.
func (s *SOCKSProxy) SetTrafficFilter(filter *TrafficFilter) {
	if filter != nil {
		s.trafficFilter = filter
	}
}
