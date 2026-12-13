// Package service provides I2P service exposure functionality for Docker containers.package service

// This package implements automatic I2P service exposure for containers that expose ports.
// When a container exposes ports (e.g., via docker run -p or EXPOSE in Dockerfile),
// this package automatically creates I2P server tunnels and generates .b32.i2p addresses
// that external I2P users can use to access the services.
//
// Key features:
// - Automatic port detection from container options and environment variables
// - I2P server tunnel creation and management
// - .b32.i2p address generation from I2P destination keys
// - Persistent destination key storage for consistent service addresses
// - Integration with NetworkManager for endpoint lifecycle management
package service

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"io"
	"log"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	i2pbase64 "github.com/go-i2p/common/base64"
	"github.com/go-i2p/go-docker-network-i2p/pkg/i2p"
	"github.com/go-i2p/go-forward/config"
	"github.com/go-i2p/go-forward/packet"
	"github.com/go-i2p/go-forward/stream"
)

// ExposureType represents how a port should be exposed.
type ExposureType string

const (
	// ExposureTypeI2P exposes the port to I2P network only (default)
	ExposureTypeI2P ExposureType = "i2p"
	// ExposureTypeIP exposes the port to specific IP interface
	ExposureTypeIP ExposureType = "ip"
)

// ExposedPort represents a port that should be exposed over I2P.
type ExposedPort struct {
	// ContainerPort is the port inside the container
	ContainerPort int
	// Protocol is the protocol (tcp/udp)
	Protocol string
	// ServiceName is an optional name for the service
	ServiceName string
	// ExposureType defines how the port should be exposed (i2p or ip)
	ExposureType ExposureType `json:"exposure_type,omitempty"`
	// TargetIP is the IP address for IP-based exposure (only used when ExposureType is "ip")
	TargetIP string `json:"target_ip,omitempty"`
	// HostPort is the port on the host to bind (only used for -p port mappings, defaults to ContainerPort)
	HostPort int `json:"host_port,omitempty"`
}

// NetworkExposureConfig defines network-level exposure defaults.
type NetworkExposureConfig struct {
	// DefaultExposureType is the default exposure type for ports without explicit configuration
	DefaultExposureType ExposureType
	// AllowIPExposure determines if IP-based exposure is permitted
	AllowIPExposure bool
}

// Exposure represents an I2P service exposure configuration.
type Exposure struct {
	// ContainerID identifies the container providing the service
	ContainerID string
	// Port is the exposed port configuration
	Port ExposedPort
	// Tunnel is the I2P server tunnel for this service (nil for IP exposure)
	Tunnel *i2p.Tunnel
	// Destination is the I2P destination address (.b32.i2p format) or IP:port for IP exposure
	Destination string
	// TunnelName is the internal name for the tunnel
	TunnelName string
	// Forwarder handles port forwarding for IP exposure (nil for I2P exposure)
	Forwarder *PortForwarder
}

// PortForwarder manages TCP/UDP port forwarding from host to container.
type PortForwarder struct {
	// protocol is either "tcp" or "udp"
	protocol string
	// listener accepts TCP connections on the host interface (nil for UDP)
	listener net.Listener
	// packetConn handles UDP packets on the host interface (nil for TCP)
	packetConn net.PacketConn
	// targetAddr is the container IP:port to forward to
	targetAddr string
	// ctx provides cancellation context
	ctx context.Context
	// cancel cancels the context
	cancel context.CancelFunc
	// wg tracks active forwarding goroutines
	wg sync.WaitGroup
}

// ExposureManager manages I2P service exposure for containers.
//
// The manager handles automatic detection of exposed ports, creation of
// I2P server tunnels, and generation of .b32.i2p addresses for services.
type ExposureManager struct {
	// tunnelMgr provides I2P tunnel management capabilities
	tunnelMgr *i2p.TunnelManager

	// exposures tracks all active service exposures by container ID
	exposures map[string][]*Exposure

	// mutex protects concurrent access to exposures
	mutex sync.RWMutex

	// ctx provides cancellation context
	ctx context.Context

	// cancel cancels the context
	cancel context.CancelFunc
}

// NewExposureManager creates a new service exposure manager.
//
// The manager requires a TunnelManager to create I2P server tunnels for exposed services.
func NewExposureManager(tunnelMgr *i2p.TunnelManager) (*ExposureManager, error) {
	if tunnelMgr == nil {
		return nil, fmt.Errorf("tunnel manager cannot be nil")
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &ExposureManager{
		tunnelMgr: tunnelMgr,
		exposures: make(map[string][]*Exposure),
		ctx:       ctx,
		cancel:    cancel,
	}, nil
}

// DetectExposedPorts analyzes container options to identify exposed ports.
//
// This method examines Docker container options and environment variables to
// identify ports that should be exposed over I2P. It supports various formats
// with priority-based configuration:
// 1. Docker labels (i2p.expose.*) - highest priority
// 2. Docker EXPOSE directives - medium priority
// 3. Environment variables indicating exposed services - lowest priority
//
// Labels allow explicit control over exposure type (i2p or ip) and take
// precedence over automatically detected ports. Ports detected from EXPOSE
// directives and environment variables default to I2P exposure for backward
// compatibility.
func (sem *ExposureManager) DetectExposedPorts(containerID string, options map[string]interface{}) ([]ExposedPort, error) {
	if containerID == "" {
		return nil, fmt.Errorf("container ID cannot be empty")
	}

	var ports []ExposedPort

	// 1. Check for explicit label-based configuration (highest priority)
	if labelPorts := sem.extractPortsFromLabels(options); len(labelPorts) > 0 {
		ports = append(ports, labelPorts...)
	}

	// 2. Check for exposed ports in container options (medium priority)
	if exposedPorts := sem.extractPortsFromOptions(options); len(exposedPorts) > 0 {
		// Add ports not already configured via labels with the same exposure type
		// This allows same port with different exposure types (e.g., both I2P and IP)
		for _, port := range exposedPorts {
			// Default to I2P exposure for auto-detected ports (backward compatibility)
			port.ExposureType = ExposureTypeI2P
			if !sem.isPortConfigured(port.ContainerPort, port.ExposureType, ports) {
				ports = append(ports, port)
			}
		}
	}

	// 3. Check for environment variables indicating services (lowest priority)
	if envPorts := sem.extractPortsFromEnvironment(options); len(envPorts) > 0 {
		for _, port := range envPorts {
			// Default to I2P exposure for auto-detected ports (backward compatibility)
			port.ExposureType = ExposureTypeI2P
			if !sem.isPortConfigured(port.ContainerPort, port.ExposureType, ports) {
				ports = append(ports, port)
			}
		}
	}

	// Deduplicate ports with exposure type consideration
	seen := make(map[string]bool)
	var uniquePorts []ExposedPort
	for _, port := range ports {
		// Include ExposureType in uniqueness key to allow same port with different exposure types
		key := fmt.Sprintf("%d/%s/%s", port.ContainerPort, port.Protocol, port.ExposureType)
		if !seen[key] {
			seen[key] = true
			uniquePorts = append(uniquePorts, port)
		}
	}

	log.Printf("Detected %d exposed ports for container %s", len(uniquePorts), containerID)
	return uniquePorts, nil
}

// extractPortsFromOptions extracts exposed ports from Docker container options.
//
// This method parses Docker container options looking for port specifications
// in various formats that Docker supports.
func (sem *ExposureManager) extractPortsFromOptions(options map[string]interface{}) []ExposedPort {
	var ports []ExposedPort

	// Check for "ExposedPorts" option (Docker format)
	if exposedPorts, ok := options["ExposedPorts"]; ok {
		if portsMap, ok := exposedPorts.(map[string]interface{}); ok {
			for portSpec := range portsMap {
				if port := sem.parsePortSpec(portSpec); port != nil {
					ports = append(ports, *port)
				}
			}
		}
	}

	// Check for "com.docker.network.portmap" option
	if portMap, ok := options["com.docker.network.portmap"]; ok {
		if portList, ok := portMap.([]interface{}); ok {
			for _, portInfo := range portList {
				if portData, ok := portInfo.(map[string]interface{}); ok {
					if port := sem.parsePortMapping(portData); port != nil {
						ports = append(ports, *port)
					}
				}
			}
		}
	}

	return ports
}

// extractPortsFromEnvironment extracts port information from environment variables.
//
// This method looks for common environment variable patterns that indicate
// services and their ports (e.g., PORT=8080, HTTP_PORT=80, etc.).
func (sem *ExposureManager) extractPortsFromEnvironment(options map[string]interface{}) []ExposedPort {
	var ports []ExposedPort

	// Check for environment variables in options
	if env, ok := options["Env"]; ok {
		if envList, ok := env.([]interface{}); ok {
			for _, envVar := range envList {
				if envStr, ok := envVar.(string); ok {
					if port := sem.parseEnvironmentPort(envStr); port != nil {
						ports = append(ports, *port)
					}
				}
			}
		}
	}

	return ports
}

// parsePortSpec parses a Docker port specification (e.g., "80/tcp", "443/tcp").
func (sem *ExposureManager) parsePortSpec(portSpec string) *ExposedPort {
	// Match pattern like "80/tcp" or "443/udp"
	re := regexp.MustCompile(`^(\d+)/(tcp|udp)$`)
	matches := re.FindStringSubmatch(portSpec)
	if len(matches) != 3 {
		return nil
	}

	port, err := strconv.Atoi(matches[1])
	if err != nil || port <= 0 || port > 65535 {
		return nil
	}

	protocol := matches[2]

	return &ExposedPort{
		ContainerPort: port,
		Protocol:      protocol,
		ServiceName:   fmt.Sprintf("service-%d", port),
	}
}

// parsePortMapping parses Docker port mapping information.
func (sem *ExposureManager) parsePortMapping(portData map[string]interface{}) *ExposedPort {
	// Extract container port
	containerPort, ok := portData["ContainerPort"]
	if !ok {
		return nil
	}

	var port int
	switch v := containerPort.(type) {
	case int:
		port = v
	case float64:
		port = int(v)
	case string:
		var err error
		port, err = strconv.Atoi(v)
		if err != nil {
			return nil
		}
	default:
		return nil
	}

	if port <= 0 || port > 65535 {
		return nil
	}

	// Extract protocol (default to TCP)
	protocol := "tcp"
	if proto, ok := portData["Protocol"]; ok {
		if protoStr, ok := proto.(string); ok {
			protocol = strings.ToLower(protoStr)
		}
	}

	return &ExposedPort{
		ContainerPort: port,
		Protocol:      protocol,
		ServiceName:   fmt.Sprintf("service-%d", port),
	}
}

// parseEnvironmentPort parses environment variables for port information.
func (sem *ExposureManager) parseEnvironmentPort(envVar string) *ExposedPort {
	// Look for patterns like "PORT=8080", "HTTP_PORT=80", "SERVICE_PORT=3000"
	portPatterns := []string{
		`^PORT=(\d+)$`,
		`^HTTP_PORT=(\d+)$`,
		`^HTTPS_PORT=(\d+)$`,
		`^SERVICE_PORT=(\d+)$`,
		`^APP_PORT=(\d+)$`,
		`^SERVER_PORT=(\d+)$`,
	}

	for _, pattern := range portPatterns {
		re := regexp.MustCompile(pattern)
		matches := re.FindStringSubmatch(envVar)
		if len(matches) == 2 {
			port, err := strconv.Atoi(matches[1])
			if err != nil || port <= 0 || port > 65535 {
				continue
			}

			// Determine service name from environment variable name
			serviceName := "service"
			if idx := strings.Index(envVar, "="); idx > 0 {
				envName := strings.ToLower(envVar[:idx])
				if strings.Contains(envName, "http") {
					serviceName = "http"
				} else if strings.Contains(envName, "app") {
					serviceName = "app"
				} else if strings.Contains(envName, "server") {
					serviceName = "server"
				}
			}

			return &ExposedPort{
				ContainerPort: port,
				Protocol:      "tcp", // Default to TCP for environment-specified ports
				ServiceName:   fmt.Sprintf("%s-%d", serviceName, port),
			}
		}
	}

	return nil
}

// extractPortsFromLabels extracts port exposure configuration from Docker labels.
//
// This method looks for labels with the prefix "i2p.expose." and parses them to
// determine how ports should be exposed. Label format:
//   - i2p.expose.80=i2p          (expose port 80 to I2P network)
//   - i2p.expose.443=ip:127.0.0.1 (expose port 443 to localhost IP)
func (sem *ExposureManager) extractPortsFromLabels(options map[string]interface{}) []ExposedPort {
	var ports []ExposedPort

	// Look for Labels in options
	if labels, ok := options["Labels"]; ok {
		if labelMap, ok := labels.(map[string]interface{}); ok {
			for key, value := range labelMap {
				if strings.HasPrefix(key, "i2p.expose.") {
					if port := sem.parseExposureLabel(key, value); port != nil {
						ports = append(ports, *port)
					}
				}
			}
		}
	}

	return ports
}

// parseExposureLabel parses individual exposure labels.
//
// Label formats supported:
//   - i2p.expose.80=i2p          (expose port 80 to I2P)
//   - i2p.expose.443=ip:127.0.0.1 (expose port 443 to localhost)
//
// Returns nil if the label format is invalid.
func (sem *ExposureManager) parseExposureLabel(key string, value interface{}) *ExposedPort {
	// Extract port number from label key (e.g., "i2p.expose.80" -> "80")
	portStr := strings.TrimPrefix(key, "i2p.expose.")
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		log.Printf("Warning: Invalid port in label %s: %v", key, err)
		return nil
	}

	// Parse value (exposure configuration)
	valueStr, ok := value.(string)
	if !ok {
		log.Printf("Warning: Invalid value type for label %s", key)
		return nil
	}

	// Parse exposure configuration
	// Format: "i2p" or "ip:127.0.0.1"
	parts := strings.SplitN(valueStr, ":", 2)
	exposureType := ExposureType(parts[0])

	// Validate exposure type
	if exposureType != ExposureTypeI2P && exposureType != ExposureTypeIP {
		log.Printf("Warning: Invalid exposure type in label %s: %s", key, exposureType)
		return nil
	}

	var targetIP string
	if len(parts) > 1 {
		targetIP = parts[1]
	}

	// If exposure type is IP but no target IP specified, default to localhost
	if exposureType == ExposureTypeIP && targetIP == "" {
		targetIP = "127.0.0.1"
	}

	// Validate IP address format when provided and not empty
	if targetIP != "" && net.ParseIP(targetIP) == nil {
		log.Printf("Warning: Invalid target IP in label %s: %s", key, targetIP)
		return nil
	}

	return &ExposedPort{
		ContainerPort: port,
		Protocol:      "tcp",
		ServiceName:   fmt.Sprintf("service-%d", port),
		ExposureType:  exposureType,
		TargetIP:      targetIP,
	}
}

// isPortConfigured checks if a port with a specific exposure type is already configured.
//
// This helper method is used to implement priority-based port configuration,
// where labels take precedence over Docker EXPOSE directives and environment variables.
// It considers both port number AND exposure type, allowing the same port to be exposed
// via different types (e.g., both I2P and IP) as documented.
// isPortConfigured checks if a port with specific exposure type is already configured.
//
// This allows the same port number to be exposed with different exposure types
// (e.g., port 80 can be exposed via both I2P and IP simultaneously).
func (sem *ExposureManager) isPortConfigured(port int, exposureType ExposureType, configuredPorts []ExposedPort) bool {
	for _, p := range configuredPorts {
		if p.ContainerPort == port && p.ExposureType == exposureType {
			return true
		}
	}
	return false
}

// isPortConfiguredAny checks if a port is configured with any exposure type.
//
// This is used for strict priority enforcement where any configuration
// of a port (regardless of exposure type) blocks further auto-detection.
func (sem *ExposureManager) isPortConfiguredAny(port int, configuredPorts []ExposedPort) bool {
	for _, p := range configuredPorts {
		if p.ContainerPort == port {
			return true
		}
	}
	return false
}

// createIPExposure creates an IP-based service exposure.
//
// This creates a direct IP:port exposure without I2P tunneling. The service
// is made available on the specified target IP (defaults to 127.0.0.1).
// This is useful for local development or when I2P anonymity is not required.
//
// Unlike I2P exposure which creates .b32.i2p addresses, IP exposure provides
// standard IP:port access to the container service using go-forward for
// efficient TCP port forwarding.
func (sem *ExposureManager) createIPExposure(containerID string, containerIP net.IP, port ExposedPort) (*Exposure, error) {
	// Validate and set default target IP
	targetIP := port.TargetIP
	if targetIP == "" {
		targetIP = "127.0.0.1"
	}

	// Validate the target IP address
	parsedIP := net.ParseIP(targetIP)
	if parsedIP == nil {
		return nil, fmt.Errorf("invalid target IP address: %s", targetIP)
	}

	// Determine host port (defaults to container port if not specified)
	hostPort := port.HostPort
	if hostPort == 0 {
		hostPort = port.ContainerPort
	}

	// Generate unique exposure name
	exposureName := fmt.Sprintf("ip-%s-%s-%d", containerID, port.ServiceName, port.ContainerPort)

	// Format listen address (brackets needed for IPv6 in net.Listen)
	listenAddr := fmt.Sprintf("%s:%d", targetIP, hostPort)
	if parsedIP.To4() == nil {
		// IPv6 address - use bracket notation for listener
		listenAddr = fmt.Sprintf("[%s]:%d", targetIP, hostPort)
	}

	// Format destination (without brackets, for consistency with documentation)
	destination := fmt.Sprintf("%s:%d", targetIP, hostPort)

	// Format container target address
	containerAddr := fmt.Sprintf("%s:%d", containerIP.String(), port.ContainerPort)

	// Determine protocol (default to TCP if not specified)
	protocol := strings.ToLower(port.Protocol)
	if protocol == "" {
		protocol = "tcp"
	}

	// Create port forwarder with protocol support
	forwarder, err := newPortForwarder(protocol, listenAddr, containerAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to create port forwarder for %s: %w", exposureName, err)
	}

	log.Printf("IP exposure created: %s/%s -> %s (container %s)", listenAddr, protocol, containerAddr, containerID)

	return &Exposure{
		ContainerID: containerID,
		Port:        port,
		Tunnel:      nil, // No I2P tunnel for IP exposure
		Destination: destination,
		TunnelName:  exposureName,
		Forwarder:   forwarder,
	}, nil
}

// newPortForwarder creates and starts a new port forwarder for TCP or UDP.
func newPortForwarder(protocol, listenAddr, targetAddr string) (*PortForwarder, error) {
	ctx, cancel := context.WithCancel(context.Background())

	pf := &PortForwarder{
		protocol:   protocol,
		targetAddr: targetAddr,
		ctx:        ctx,
		cancel:     cancel,
	}

	switch protocol {
	case "tcp":
		listener, err := net.Listen("tcp", listenAddr)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("failed to listen on tcp %s: %w", listenAddr, err)
		}
		pf.listener = listener

		// Start accepting TCP connections
		pf.wg.Add(1)
		go pf.acceptLoop()

	case "udp":
		packetConn, err := net.ListenPacket("udp", listenAddr)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("failed to listen on udp %s: %w", listenAddr, err)
		}
		pf.packetConn = packetConn

		// Start forwarding UDP packets
		pf.wg.Add(1)
		go pf.forwardPackets()

	default:
		cancel()
		return nil, fmt.Errorf("unsupported protocol: %s (must be tcp or udp)", protocol)
	}

	return pf, nil
}

// acceptLoop accepts incoming connections and forwards them to the target.
func (pf *PortForwarder) acceptLoop() {
	defer pf.wg.Done()

	for {
		conn, err := pf.listener.Accept()
		if err != nil {
			select {
			case <-pf.ctx.Done():
				return // Shutdown requested
			default:
				log.Printf("Error accepting connection: %v", err)
				return
			}
		}

		// Handle connection in separate goroutine
		pf.wg.Add(1)
		go pf.handleConnection(conn)
	}
}

// handleConnection forwards a single TCP connection to the target.
func (pf *PortForwarder) handleConnection(clientConn net.Conn) {
	defer pf.wg.Done()
	defer clientConn.Close()

	// Connect to container
	targetConn, err := net.DialTimeout("tcp", pf.targetAddr, 10*time.Second)
	if err != nil {
		log.Printf("Failed to connect to target %s: %v", pf.targetAddr, err)
		return
	}
	defer targetConn.Close()

	// Use go-forward to handle bidirectional forwarding
	cfg := config.DefaultConfig()
	cfg.EnableMetrics = false // Disable metrics for simplicity

	if err := stream.Forward(pf.ctx, clientConn, targetConn, cfg); err != nil {
		if err != context.Canceled && err != io.EOF {
			log.Printf("TCP forwarding error for %s: %v", pf.targetAddr, err)
		}
	}
}

// forwardPackets handles UDP packet forwarding between host and container.
func (pf *PortForwarder) forwardPackets() {
	defer pf.wg.Done()

	// Connect to container UDP endpoint
	targetConn, err := net.ListenPacket("udp", ":0")
	if err != nil {
		log.Printf("Failed to create UDP target connection: %v", err)
		return
	}
	defer targetConn.Close()

	// Resolve target address
	targetAddr, err := net.ResolveUDPAddr("udp", pf.targetAddr)
	if err != nil {
		log.Printf("Failed to resolve target address %s: %v", pf.targetAddr, err)
		return
	}

	// Create a simple UDP forwarder that maps client addresses to target
	// Note: This is a simplified implementation. For production, consider
	// using a more sophisticated NAT table with connection tracking.
	cfg := config.DefaultConfig()
	cfg.EnableMetrics = false

	// Create a wrapped packet connection that always sends to the target address
	wrappedTarget := &udpTargetConn{
		PacketConn: targetConn,
		targetAddr: targetAddr,
	}

	// Use go-forward for bidirectional UDP forwarding
	if err := packet.Forward(pf.ctx, pf.packetConn, wrappedTarget, cfg); err != nil {
		if err != context.Canceled {
			log.Printf("UDP forwarding error for %s: %v", pf.targetAddr, err)
		}
	}
}

// udpTargetConn wraps a PacketConn to always write to a fixed target address
type udpTargetConn struct {
	net.PacketConn
	targetAddr net.Addr
}

func (u *udpTargetConn) WriteTo(p []byte, _ net.Addr) (n int, err error) {
	return u.PacketConn.WriteTo(p, u.targetAddr)
}

// Stop stops the port forwarder and waits for all connections to close.
func (pf *PortForwarder) Stop() error {
	pf.cancel()

	// Close listener/packet connection to stop accepting new connections
	if pf.listener != nil {
		if err := pf.listener.Close(); err != nil {
			log.Printf("Error closing TCP listener: %v", err)
		}
	}
	if pf.packetConn != nil {
		if err := pf.packetConn.Close(); err != nil {
			log.Printf("Error closing UDP packet connection: %v", err)
		}
	}

	// Wait for all forwarding goroutines to finish
	pf.wg.Wait()

	return nil
}

// createI2PExposure creates an I2P-based service exposure.
//
// This method wraps the existing createExposure logic and is named
// explicitly to distinguish it from IP-based exposures. It creates an I2P
// server tunnel that allows external I2P users to access the container service.
func (sem *ExposureManager) createI2PExposure(containerID, networkID string, containerIP net.IP, port ExposedPort) (*Exposure, error) {
	return sem.createExposure(containerID, networkID, containerIP, port)
}

// ExposeServices creates service exposures for the specified ports based on their exposure type.
//
// This method supports two exposure types:
// - I2P exposure: Creates I2P server tunnels with .b32.i2p addresses (fully functional)
// - IP exposure: Returns an error as this feature is not yet implemented
//
// The method routes each port to the appropriate exposure handler based on
// its ExposureType field. If no ExposureType is specified, it defaults to
// I2P exposure for backward compatibility.
func (sem *ExposureManager) ExposeServices(containerID, networkID string, containerIP net.IP, ports []ExposedPort) ([]*Exposure, error) {
	if containerID == "" {
		return nil, fmt.Errorf("container ID cannot be empty")
	}
	if networkID == "" {
		return nil, fmt.Errorf("network ID cannot be empty")
	}
	if containerIP == nil {
		return nil, fmt.Errorf("container IP cannot be nil")
	}

	sem.mutex.Lock()
	defer sem.mutex.Unlock()

	var exposures []*Exposure

	for _, port := range ports {
		var exposure *Exposure
		var err error

		// Route to appropriate exposure handler based on type
		switch port.ExposureType {
		case ExposureTypeI2P:
			exposure, err = sem.createI2PExposure(containerID, networkID, containerIP, port)
		case ExposureTypeIP:
			exposure, err = sem.createIPExposure(containerID, containerIP, port)
		default:
			// Default to I2P for backward compatibility and unknown types
			port.ExposureType = ExposureTypeI2P
			exposure, err = sem.createI2PExposure(containerID, networkID, containerIP, port)
		}

		if err != nil {
			log.Printf("Warning: Failed to expose %s service on port %d for container %s: %v",
				port.ExposureType, port.ContainerPort, containerID, err)
			continue
		}

		exposures = append(exposures, exposure)
		log.Printf("Successfully exposed %s service %s for container %s on %s",
			port.ExposureType, exposure.TunnelName, containerID, exposure.Destination)
	}

	// Store exposures for this container. Append to any exposures already tracked
	// for this container rather than overwriting them: a later call (e.g. a -p
	// port mapping programmed via ProgramExternalConnectivity after Join) must not
	// drop the tracking of earlier exposures, or their tunnels/forwarders would be
	// orphaned and never cleaned up (F-09).
	sem.exposures[containerID] = append(sem.exposures[containerID], exposures...)

	log.Printf("Successfully exposed %d services for container %s", len(exposures), containerID)
	return exposures, nil
}

// createExposure creates a single I2P service exposure.
func (sem *ExposureManager) createExposure(containerID, networkID string, containerIP net.IP, port ExposedPort) (*Exposure, error) {
	// Generate unique tunnel name
	tunnelName := fmt.Sprintf("%s-%s-%d", containerID, port.ServiceName, port.ContainerPort)

	// Create tunnel configuration
	tunnelConfig := &i2p.TunnelConfig{
		Name:        tunnelName,
		Type:        i2p.TunnelTypeServer,
		LocalHost:   containerIP.String(),
		LocalPort:   port.ContainerPort,
		ContainerID: containerID,
		Options:     i2p.DefaultTunnelOptions(),
	}

	// Create the I2P server tunnel
	tunnel, err := sem.tunnelMgr.CreateTunnel(tunnelConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create server tunnel for port %d: %w", port.ContainerPort, err)
	}

	// Generate .b32.i2p address from tunnel destination
	b32Address, err := sem.generateB32Address(tunnel.GetConfig().Destination)
	if err != nil {
		// Clean up tunnel on failure
		sem.tunnelMgr.DestroyTunnel(tunnelName)
		return nil, fmt.Errorf("failed to generate .b32.i2p address: %w", err)
	}

	return &Exposure{
		ContainerID: containerID,
		Port:        port,
		Tunnel:      tunnel,
		Destination: b32Address,
		TunnelName:  tunnelName,
	}, nil
}

// generateB32Address generates a .b32.i2p address from an I2P destination.
//
// I2P .b32.i2p addresses are derived by SHA-256 hashing the raw destination
// bytes (decoded from base64), then base32-encoding all 32 hash bytes to
// produce a 52-character address per the I2P specification.
func (sem *ExposureManager) generateB32Address(destination string) (string, error) {
	if destination == "" {
		return "", fmt.Errorf("destination cannot be empty")
	}

	// Decode the I2P base64 destination to raw bytes
	destBytes, err := i2pbase64.DecodeString(destination)
	if err != nil {
		return "", fmt.Errorf("failed to decode destination: %w", err)
	}

	// SHA-256 hash the raw destination bytes
	hash := sha256.Sum256(destBytes)

	// Base32-encode all 32 bytes of the hash
	b32 := base32.StdEncoding.EncodeToString(hash[:])

	// Convert to lowercase and remove padding for I2P format
	b32 = strings.ToLower(strings.TrimRight(b32, "="))

	return fmt.Sprintf("%s.b32.i2p", b32), nil
}

// GetServiceExposures returns all service exposures for a container.
func (sem *ExposureManager) GetServiceExposures(containerID string) []*Exposure {
	sem.mutex.RLock()
	defer sem.mutex.RUnlock()

	exposures, exists := sem.exposures[containerID]
	if !exists {
		return nil
	}

	// Return a copy to prevent external modification
	result := make([]*Exposure, len(exposures))
	copy(result, exposures)
	return result
}

// CleanupServices removes all service exposures for a container.
//
// This method should be called when a container is being removed to clean up
// associated I2P server tunnels and free resources.
func (sem *ExposureManager) CleanupServices(containerID string) error {
	if containerID == "" {
		return fmt.Errorf("container ID cannot be empty")
	}

	sem.mutex.Lock()
	defer sem.mutex.Unlock()

	return sem.cleanupServicesLocked(containerID)
}

// cleanupServicesLocked cleans up a container's exposures. The caller must hold
// sem.mutex. Split out so Shutdown can clean up every container without
// re-acquiring the (non-reentrant) sem.mutex (F-02).
func (sem *ExposureManager) cleanupServicesLocked(containerID string) error {
	exposures, exists := sem.exposures[containerID]
	if !exists {
		return nil // Nothing to clean up
	}

	var errors []string

	// Clean up all tunnels and forwarders for this container
	for _, exposure := range exposures {
		// Clean up I2P tunnel if present
		if exposure.Tunnel != nil {
			if err := sem.tunnelMgr.DestroyTunnel(exposure.TunnelName); err != nil {
				errors = append(errors, fmt.Sprintf("failed to destroy tunnel %s: %v", exposure.TunnelName, err))
			}
		}

		// Clean up port forwarder if present
		if exposure.Forwarder != nil {
			log.Printf("Stopping port forwarder for %s", exposure.TunnelName)
			if err := exposure.Forwarder.Stop(); err != nil {
				errors = append(errors, fmt.Sprintf("failed to stop forwarder %s: %v", exposure.TunnelName, err))
			}
		}
	}

	// Remove exposures from tracking
	delete(sem.exposures, containerID)

	if len(errors) > 0 {
		return fmt.Errorf("cleanup errors: %s", strings.Join(errors, "; "))
	}

	log.Printf("Successfully cleaned up %d service exposures for container %s", len(exposures), containerID)
	return nil
}

// Shutdown gracefully shuts down the service exposure manager.
func (sem *ExposureManager) Shutdown() error {
	sem.cancel()

	sem.mutex.Lock()
	defer sem.mutex.Unlock()

	var errors []string

	// Snapshot container IDs before cleaning up: cleanupServicesLocked deletes
	// from the map we are iterating.
	containerIDs := make([]string, 0, len(sem.exposures))
	for containerID := range sem.exposures {
		containerIDs = append(containerIDs, containerID)
	}

	// Clean up all exposures
	for _, containerID := range containerIDs {
		if err := sem.cleanupServicesLocked(containerID); err != nil {
			errors = append(errors, fmt.Sprintf("failed to cleanup services for container %s: %v", containerID, err))
		}
	}

	if len(errors) > 0 {
		return fmt.Errorf("shutdown errors: %s", strings.Join(errors, "; "))
	}

	log.Printf("ExposureManager shutdown complete")
	return nil
}
