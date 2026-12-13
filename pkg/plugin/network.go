// Package plugin provides network lifecycle management for I2P Docker networks.
//
// This file implements Docker's Container Network Model (CNM) network lifecycle
// operations, integrating I2P connectivity with Docker's networking system.
package plugin

import (
	"fmt"
	"log"
	"net"
	"strings"
	"sync"

	"github.com/go-i2p/go-docker-network-i2p/pkg/i2p"
	"github.com/go-i2p/go-docker-network-i2p/pkg/proxy"
	"github.com/go-i2p/go-docker-network-i2p/pkg/service"
)

// I2PNetwork represents an I2P network managed by the plugin.
//
// Each I2P network provides isolated networking for containers that need
// to communicate over I2P. Networks manage IP allocation and route traffic
// through I2P tunnels.
type I2PNetwork struct {
	// ID uniquely identifies this network in Docker
	ID string

	// Name is the human-readable network name
	Name string

	// Subnet defines the IP address range for this network
	Subnet *net.IPNet

	// Gateway is the gateway IP address for this network
	Gateway net.IP

	// TunnelManager handles I2P tunnel creation and management
	TunnelManager *i2p.TunnelManager

	// Endpoints tracks active endpoints (containers) on this network
	Endpoints map[string]*I2PEndpoint

	// IPAllocator manages IP address allocation for containers
	IPAllocator *IPAllocator

	// Options stores network-level configuration options
	Options map[string]interface{}

	// ExposureConfig defines service exposure defaults for this network
	ExposureConfig service.NetworkExposureConfig

	// mutex protects concurrent access to network state
	mutex sync.RWMutex
}

// I2PEndpoint represents a container endpoint on an I2P network.
//
// Endpoints provide the connection point between containers and the I2P network,
// managing IP addresses and I2P tunnel configuration.
type I2PEndpoint struct {
	// ID uniquely identifies this endpoint
	ID string

	// NetworkID identifies the network this endpoint belongs to
	NetworkID string

	// ContainerID identifies the container using this endpoint
	ContainerID string

	// IPAddress is the assigned IP address for this endpoint
	IPAddress net.IP

	// MacAddress is the assigned MAC address for this endpoint
	MacAddress string

	// ClientTunnels are I2P client tunnels for outbound connections
	ClientTunnels map[string]*i2p.Tunnel

	// ServerTunnels are I2P server tunnels for inbound connections
	ServerTunnels map[string]*i2p.Tunnel

	// ServiceExposures contains I2P addresses for exposed services
	ServiceExposures []*service.Exposure
}

// NetworkManager manages I2P networks and their lifecycle.
//
// The NetworkManager maintains network state and coordinates between Docker's
// network operations and I2P tunnel management. It ensures proper cleanup
// and resource management throughout the network lifecycle.
type NetworkManager struct {
	// networks tracks all active I2P networks
	networks map[string]*I2PNetwork

	// tunnelMgr provides I2P tunnel management capabilities
	tunnelMgr *i2p.TunnelManager

	// proxyMgr handles transparent I2P proxying for containers
	proxyMgr *proxy.Manager

	// serviceMgr handles I2P service exposure for containers
	serviceMgr *service.ExposureManager

	// defaultSubnet defines the base subnet for I2P networks
	defaultSubnet *net.IPNet

	// defaultGateway is the gateway used when a network is created without IPAM
	// data and no per-network gateway is derived. Empty means "derive from subnet".
	defaultGateway net.IP

	// defaultNetworkName is the fallback network name when Docker's options do
	// not carry one.
	defaultNetworkName string

	// subnetCounter tracks the next third-octet to allocate for auto-assigned subnets
	subnetCounter uint8

	// mutex protects concurrent access to network manager state
	mutex sync.RWMutex
}

// NewNetworkManager creates a new network manager for I2P networks.
//
// The manager requires a TunnelManager to handle I2P connectivity for networks.
func NewNetworkManager(tunnelMgr *i2p.TunnelManager) (*NetworkManager, error) {
	if tunnelMgr == nil {
		return nil, fmt.Errorf("tunnel manager cannot be nil")
	}

	// Define the default subnet for I2P networks
	_, defaultSubnet, err := net.ParseCIDR("172.20.0.0/16")
	if err != nil {
		return nil, fmt.Errorf("failed to parse default subnet: %w", err)
	}

	// Create proxy configuration with default settings
	proxyConfig := proxy.DefaultConfig(defaultSubnet)

	// Create proxy manager for transparent I2P proxying
	proxyMgr := proxy.NewManager(proxyConfig, tunnelMgr)

	// Create service exposure manager for I2P service exposure
	serviceMgr, err := service.NewExposureManager(tunnelMgr)
	if err != nil {
		return nil, fmt.Errorf("failed to create service exposure manager: %w", err)
	}

	return &NetworkManager{
		networks:      make(map[string]*I2PNetwork),
		tunnelMgr:     tunnelMgr,
		proxyMgr:      proxyMgr,
		serviceMgr:    serviceMgr,
		defaultSubnet: defaultSubnet,
	}, nil
}

// SetIptablesChecker overrides the default iptables availability checker.
// This is primarily useful for testing.
func (nm *NetworkManager) SetIptablesChecker(checker proxy.IptablesChecker) {
	nm.proxyMgr.SetIptablesChecker(checker)
}

// SetNetworkDefaults applies operator-configured defaults for the base subnet,
// gateway and network name. Without this, those configuration values (loaded
// from env/file/flags) would be validated but never actually used, since the
// network layer otherwise hardcodes 172.20.0.0/16 (F-14). Must be called before
// any network is created.
func (nm *NetworkManager) SetNetworkDefaults(subnetCIDR, gateway, networkName string) error {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	if networkName != "" {
		nm.defaultNetworkName = networkName
	}

	if subnetCIDR != "" {
		_, subnet, err := net.ParseCIDR(subnetCIDR)
		if err != nil {
			return fmt.Errorf("invalid IPAM subnet %q: %w", subnetCIDR, err)
		}
		nm.defaultSubnet = subnet
		nm.proxyMgr.SetContainerSubnet(subnet)
	}

	if gateway != "" {
		ip := net.ParseIP(gateway)
		if ip == nil {
			return fmt.Errorf("invalid gateway %q", gateway)
		}
		nm.defaultGateway = ip
	}

	return nil
}

// CreateNetwork creates a new I2P network.
//
// This method implements Docker's CreateNetwork operation, setting up the
// network infrastructure including IP allocation and I2P tunnel management.
func (nm *NetworkManager) CreateNetwork(networkID string, options map[string]interface{}, ipamData []IPAMData) error {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	// Validate network ID
	if networkID == "" {
		return fmt.Errorf("network ID cannot be empty")
	}

	// Check if network already exists
	if _, exists := nm.networks[networkID]; exists {
		return fmt.Errorf("network %s already exists", networkID)
	}

	log.Printf("Creating I2P network %s", networkID)

	// Check iptables availability on every network creation (required for traffic filtering).
	// This enforces the security requirement that iptables must be available at all times,
	// even if the proxy manager is already running from a previous network creation.
	// This prevents scenarios where iptables becomes unavailable between network creations.
	if err := nm.proxyMgr.CheckIptablesAvailability(); err != nil {
		return fmt.Errorf("iptables not available (required for traffic filtering): %w", err)
	}

	// Determine subnet for this network
	subnet, gateway, err := nm.allocateNetworkSubnet(ipamData)
	if err != nil {
		return fmt.Errorf("failed to allocate network subnet: %w", err)
	}

	// Create tunnel manager for this network
	tunnelManager := nm.tunnelMgr

	// Create IP allocator for this network
	ipAllocator := NewIPAllocator(subnet, gateway)

	// Parse network-level exposure configuration
	exposureConfig := parseNetworkExposureConfig(options)

	// Parse traffic filter configuration
	filterConfig := parseFilterConfig(options)
	allowlist, blocklist := parseFilterDestinations(options)

	// Determine the network name: prefer Docker's option, then the operator
	// configured default (F-14).
	name := getNetworkName(options)
	if name == "" {
		name = nm.defaultNetworkName
	}

	// Create the network
	network := &I2PNetwork{
		ID:             networkID,
		Name:           name,
		Subnet:         subnet,
		Gateway:        gateway,
		TunnelManager:  tunnelManager,
		Endpoints:      make(map[string]*I2PEndpoint),
		IPAllocator:    ipAllocator,
		Options:        options,
		ExposureConfig: exposureConfig,
	}

	// Store the network
	nm.networks[networkID] = network

	// Start proxy manager if this is the first network
	if len(nm.networks) == 1 && !nm.proxyMgr.IsRunning() {
		if err := nm.proxyMgr.Start(); err != nil {
			// Clean up the network if proxy start fails
			delete(nm.networks, networkID)
			return fmt.Errorf("failed to start proxy manager: %w", err)
		}
		log.Printf("Started proxy manager for transparent I2P proxying")
	}

	// Apply filter configuration (whether proxy manager is new or already running)
	nm.proxyMgr.UpdateFilterConfig(filterConfig)

	// Add allowlist/blocklist entries
	for _, dest := range allowlist {
		if err := nm.proxyMgr.AddToAllowlist(dest); err != nil {
			log.Printf("Warning: Failed to add '%s' to allowlist: %v", dest, err)
		} else {
			log.Printf("Added '%s' to traffic filter allowlist", dest)
		}
	}

	for _, dest := range blocklist {
		if err := nm.proxyMgr.AddToBlocklist(dest); err != nil {
			log.Printf("Warning: Failed to add '%s' to blocklist: %v", dest, err)
		} else {
			log.Printf("Added '%s' to traffic filter blocklist", dest)
		}
	}

	log.Printf("Successfully created I2P network %s with subnet %s", networkID, subnet)
	return nil
}

// DeleteNetwork removes an I2P network and cleans up all resources.
//
// This method implements Docker's DeleteNetwork operation, ensuring proper
// cleanup of I2P tunnels and network resources.
func (nm *NetworkManager) DeleteNetwork(networkID string) error {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	return nm.deleteNetworkLocked(networkID)
}

// deleteNetworkLocked deletes a network and cleans up its resources. The caller
// must hold nm.mutex. It is split out so Shutdown can delete every network
// without re-acquiring the (non-reentrant) nm.mutex.
func (nm *NetworkManager) deleteNetworkLocked(networkID string) error {
	// Validate network ID
	if networkID == "" {
		return fmt.Errorf("network ID cannot be empty")
	}

	network, exists := nm.networks[networkID]
	if !exists {
		return fmt.Errorf("network %s not found", networkID)
	}

	log.Printf("Deleting I2P network %s", networkID)

	// Collect the container IDs owned by this network before endpoints are torn
	// down, so we can scope the shared TunnelManager teardown to just this
	// network's tunnels (F-08). The TunnelManager is shared across all networks,
	// so a global DestroyAllTunnels would tear down other networks' tunnels.
	containerIDs := make([]string, 0, len(network.Endpoints))
	seen := make(map[string]bool)
	for _, ep := range network.Endpoints {
		if ep != nil && ep.ContainerID != "" && !seen[ep.ContainerID] {
			seen[ep.ContainerID] = true
			containerIDs = append(containerIDs, ep.ContainerID)
		}
	}

	// Clean up I2P tunnels belonging to this network's containers only, before
	// endpoints (and their container sessions) are torn down, so sub-sessions are
	// closed while their primary session is still alive.
	if len(containerIDs) > 0 {
		if err := network.TunnelManager.DestroyTunnelsForContainers(containerIDs); err != nil {
			log.Printf("Warning: Failed to destroy tunnels for network %s: %v", networkID, err)
		}
	}

	// Clean up all endpoints first
	network.mutex.Lock()
	for endpointID := range network.Endpoints {
		if err := nm.deleteEndpointInternal(network, endpointID); err != nil {
			log.Printf("Warning: Failed to clean up endpoint %s: %v", endpointID, err)
		}
	}
	network.mutex.Unlock()

	// Remove network from manager
	delete(nm.networks, networkID)

	// Stop proxy manager if this was the last network
	if len(nm.networks) == 0 && nm.proxyMgr.IsRunning() {
		if err := nm.proxyMgr.Stop(); err != nil {
			log.Printf("Warning: Failed to stop proxy manager: %v", err)
		} else {
			log.Printf("Stopped proxy manager (no networks remaining)")
		}
	}

	log.Printf("Successfully deleted I2P network %s", networkID)
	return nil
}

// GetNetwork retrieves a network by ID.
//
// Returns the network if it exists, or nil if not found.
func (nm *NetworkManager) GetNetwork(networkID string) *I2PNetwork {
	nm.mutex.RLock()
	defer nm.mutex.RUnlock()

	return nm.networks[networkID]
}

// ListNetworks returns a list of all network IDs.
//
// This provides visibility into active I2P networks for debugging and monitoring.
func (nm *NetworkManager) ListNetworks() []string {
	nm.mutex.RLock()
	defer nm.mutex.RUnlock()

	var networks []string
	for networkID := range nm.networks {
		networks = append(networks, networkID)
	}
	return networks
}

// CreateEndpoint creates a new endpoint for a container on an I2P network.
//
// This method implements Docker's CreateEndpoint operation, setting up
// the endpoint configuration but not yet connecting it to the network.
func (nm *NetworkManager) CreateEndpoint(networkID, endpointID string, options map[string]interface{}) (*I2PEndpoint, error) {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	// Validate inputs
	if networkID == "" {
		return nil, fmt.Errorf("network ID cannot be empty")
	}
	if endpointID == "" {
		return nil, fmt.Errorf("endpoint ID cannot be empty")
	}

	// Get the network
	network, exists := nm.networks[networkID]
	if !exists {
		return nil, fmt.Errorf("network %s not found", networkID)
	}

	// Check if endpoint already exists
	if _, exists := network.Endpoints[endpointID]; exists {
		return nil, fmt.Errorf("endpoint %s already exists on network %s", endpointID, networkID)
	}

	log.Printf("Creating I2P endpoint %s on network %s", endpointID, networkID)

	// Allocate IP address for the endpoint
	ipAddr, err := network.IPAllocator.AllocateIP()
	if err != nil {
		return nil, fmt.Errorf("failed to allocate IP address: %w", err)
	}

	// Generate MAC address for the endpoint
	macAddr := generateMACAddress(ipAddr)

	// Create the endpoint structure
	endpoint := &I2PEndpoint{
		ID:            endpointID,
		NetworkID:     networkID,
		IPAddress:     ipAddr,
		MacAddress:    macAddr,
		ClientTunnels: make(map[string]*i2p.Tunnel),
		ServerTunnels: make(map[string]*i2p.Tunnel),
	}

	// Store the endpoint
	network.Endpoints[endpointID] = endpoint

	log.Printf("Successfully created I2P endpoint %s on network %s", endpointID, networkID)
	return endpoint, nil
}

// getNetworkAndEndpoint validates IDs, looks up the network and endpoint.
// Caller must hold nm.mutex.
func (nm *NetworkManager) getNetworkAndEndpoint(networkID, endpointID string) (*I2PNetwork, *I2PEndpoint, error) {
	if networkID == "" {
		return nil, nil, fmt.Errorf("network ID cannot be empty")
	}
	if endpointID == "" {
		return nil, nil, fmt.Errorf("endpoint ID cannot be empty")
	}

	network, exists := nm.networks[networkID]
	if !exists {
		return nil, nil, fmt.Errorf("network %s not found", networkID)
	}

	endpoint, exists := network.Endpoints[endpointID]
	if !exists {
		return nil, nil, fmt.Errorf("endpoint %s not found on network %s", endpointID, networkID)
	}

	return network, endpoint, nil
}

// DeleteEndpoint removes an endpoint from an I2P network.
//
// This method implements Docker's DeleteEndpoint operation, cleaning up
// all I2P resources associated with the endpoint.
func (nm *NetworkManager) DeleteEndpoint(networkID, endpointID string) error {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	network, _, err := nm.getNetworkAndEndpoint(networkID, endpointID)
	if err != nil {
		return err
	}

	log.Printf("Deleting I2P endpoint %s from network %s", endpointID, networkID)

	// Use the existing internal cleanup method
	if err := nm.deleteEndpointInternal(network, endpointID); err != nil {
		return fmt.Errorf("failed to delete endpoint %s: %w", endpointID, err)
	}

	log.Printf("Successfully deleted I2P endpoint %s from network %s", endpointID, networkID)
	return nil
}

// JoinEndpoint connects a container to an I2P network through an endpoint.
//
// This method implements Docker's Join operation, allocating IP addresses
// and setting up I2P tunnels for the container.
func (nm *NetworkManager) JoinEndpoint(networkID, endpointID, containerID, sandboxKey string, options map[string]interface{}) (*I2PEndpoint, error) {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	if containerID == "" {
		return nil, fmt.Errorf("container ID cannot be empty")
	}

	network, endpoint, err := nm.getNetworkAndEndpoint(networkID, endpointID)
	if err != nil {
		return nil, err
	}

	// Check if endpoint is already joined
	if endpoint.ContainerID != "" {
		return nil, fmt.Errorf("endpoint %s is already joined to container %s", endpointID, endpoint.ContainerID)
	}

	log.Printf("Joining container %s to I2P network %s via endpoint %s", containerID, networkID, endpointID)

	// Update endpoint with container information
	endpoint.ContainerID = containerID

	// Detect and expose services for this container
	if options != nil {
		exposedPorts, err := nm.serviceMgr.DetectExposedPorts(containerID, options)
		if err != nil {
			log.Printf("Warning: Failed to detect exposed ports for container %s: %v", containerID, err)
		} else if len(exposedPorts) > 0 {
			// Apply network-level exposure defaults to ports without explicit configuration
			for i := range exposedPorts {
				if exposedPorts[i].ExposureType == "" {
					exposedPorts[i].ExposureType = network.ExposureConfig.DefaultExposureType
					log.Printf("Applied network default exposure type %s to port %d",
						network.ExposureConfig.DefaultExposureType, exposedPorts[i].ContainerPort)
				}

				// Check if IP exposure is allowed when port requests it
				if exposedPorts[i].ExposureType == service.ExposureTypeIP && !network.ExposureConfig.AllowIPExposure {
					log.Printf("Warning: IP exposure requested for port %d but not allowed by network policy, defaulting to I2P",
						exposedPorts[i].ContainerPort)
					exposedPorts[i].ExposureType = service.ExposureTypeI2P
				}
			}

			log.Printf("Container %s has %d exposed ports, creating service exposures", containerID, len(exposedPorts))

			exposures, err := nm.serviceMgr.ExposeServices(containerID, networkID, endpoint.IPAddress, exposedPorts)
			if err != nil {
				log.Printf("Warning: Failed to expose services for container %s: %v", containerID, err)
			} else {
				log.Printf("Successfully exposed %d services for container %s", len(exposures), containerID)

				// Store exposures in endpoint for retrieval via Join response
				endpoint.ServiceExposures = exposures

				// Log the service addresses for user visibility
				for _, exposure := range exposures {
					log.Printf("Service %s:%d exposed as %s", containerID, exposure.Port.ContainerPort, exposure.Destination)
				}
			}
		}
	}

	log.Printf("Container %s joined I2P network %s with IP %s via endpoint %s",
		containerID, networkID, endpoint.IPAddress.String(), endpointID)

	return endpoint, nil
}

// LeaveEndpoint disconnects a container from an I2P network.
//
// This method implements Docker's Leave operation, cleaning up
// IP allocations but preserving the endpoint for potential reuse.
func (nm *NetworkManager) LeaveEndpoint(networkID, endpointID string) error {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	network, endpoint, err := nm.getNetworkAndEndpoint(networkID, endpointID)
	if err != nil {
		return err
	}

	// Check if endpoint is actually joined
	if endpoint.ContainerID == "" {
		return nil // Already left
	}

	log.Printf("Container %s leaving I2P network %s via endpoint %s",
		endpoint.ContainerID, networkID, endpointID)

	// Clean up I2P tunnels for this endpoint
	for tunnelName, tunnel := range endpoint.ClientTunnels {
		if err := network.TunnelManager.DestroyTunnel(tunnel.GetConfig().Name); err != nil {
			log.Printf("Warning: Failed to destroy client tunnel %s: %v", tunnelName, err)
		}
	}
	endpoint.ClientTunnels = make(map[string]*i2p.Tunnel)

	for tunnelName, tunnel := range endpoint.ServerTunnels {
		if err := network.TunnelManager.DestroyTunnel(tunnel.GetConfig().Name); err != nil {
			log.Printf("Warning: Failed to destroy server tunnel %s: %v", tunnelName, err)
		}
	}
	endpoint.ServerTunnels = make(map[string]*i2p.Tunnel)

	// Check if this is the last endpoint for the container
	containerID := endpoint.ContainerID
	hasOtherEndpoints := false
	for _, ep := range network.Endpoints {
		if ep.ContainerID == containerID && ep.ID != endpointID {
			hasOtherEndpoints = true
			break
		}
	}

	// Clean up I2P service exposures if this was the last endpoint
	if !hasOtherEndpoints {
		if err := nm.serviceMgr.CleanupServices(containerID); err != nil {
			log.Printf("Warning: Failed to cleanup I2P services for container %s: %v", containerID, err)
		}
	}

	// Clean up container session if this was the last endpoint
	if !hasOtherEndpoints {
		if err := network.TunnelManager.DestroyContainerSession(containerID); err != nil {
			log.Printf("Warning: Failed to destroy container session for %s: %v", containerID, err)
		}
	}

	// Release IP address
	if endpoint.IPAddress != nil {
		network.IPAllocator.ReleaseIP(endpoint.IPAddress)
		endpoint.IPAddress = nil
	}

	// Clear container information but keep endpoint for reuse
	endpoint.ContainerID = ""
	endpoint.MacAddress = ""

	log.Printf("Container %s left I2P network %s via endpoint %s",
		containerID, networkID, endpointID)

	return nil
}

// GetEndpoint retrieves an endpoint by ID from a network.
//
// This method provides access to endpoint information for debugging and monitoring.
func (nm *NetworkManager) GetEndpoint(networkID, endpointID string) (*I2PEndpoint, error) {
	nm.mutex.RLock()
	defer nm.mutex.RUnlock()

	// Get the network
	network, exists := nm.networks[networkID]
	if !exists {
		return nil, fmt.Errorf("network %s not found", networkID)
	}

	// Get the endpoint
	endpoint, exists := network.Endpoints[endpointID]
	if !exists {
		return nil, fmt.Errorf("endpoint %s not found on network %s", endpointID, networkID)
	}

	return endpoint, nil
}

// generateMACAddress generates a MAC address based on IP address.
//
// This ensures consistent MAC addresses for the same IP allocation.
func generateMACAddress(ip net.IP) string {
	// Use a fixed prefix for I2P networks and derive from IP
	// Format: 02:42:XX:XX:XX:XX where XX comes from IP
	ipv4 := ip.To4()
	if ipv4 == nil {
		// Fallback for IPv6 or invalid IP
		return "02:42:00:00:00:01"
	}

	return fmt.Sprintf("02:42:%02x:%02x:%02x:%02x",
		ipv4[0], ipv4[1], ipv4[2], ipv4[3])
}

// allocateNetworkSubnet determines the subnet and gateway for a new network.
//
// This method handles IPAM (IP Address Management) data from Docker and
// allocates appropriate network ranges for I2P networks.
func (nm *NetworkManager) allocateNetworkSubnet(ipamData []IPAMData) (*net.IPNet, net.IP, error) {
	// If IPAM data is provided, use the first IPv4 pool
	if len(ipamData) > 0 {
		for _, data := range ipamData {
			if data.Pool != "" {
				// Parse the provided subnet
				_, subnet, err := net.ParseCIDR(data.Pool)
				if err != nil {
					return nil, nil, fmt.Errorf("invalid subnet in IPAM data: %w", err)
				}

				// Use provided gateway or calculate default
				var gateway net.IP
				if data.Gateway != "" {
					gateway = net.ParseIP(data.Gateway)
					if gateway == nil {
						return nil, nil, fmt.Errorf("invalid gateway IP: %s", data.Gateway)
					}
				} else {
					// Default to first usable IP in subnet as gateway
					gateway = calculateDefaultGateway(subnet)
				}

				return subnet, gateway, nil
			}
		}
	}

	// No IPAM data provided: allocate successive /24 subnets within the
	// configured base subnet (default 172.20.0.0/16). The counter is protected by
	// NetworkManager.mutex held by the caller.
	nm.subnetCounter++
	if nm.subnetCounter == 0 {
		return nil, nil, fmt.Errorf("subnet address space exhausted (255 auto-allocated networks)")
	}

	// Derive the /24 base from the first three octets of the configured base
	// subnet so an operator-configured IPAM_SUBNET (e.g. 10.0.0.0/16) is honored
	// instead of a hardcoded 172.20.x.0 (F-14).
	base := nm.defaultSubnet.IP.To4()
	if base == nil {
		base = net.IPv4(172, 20, 0, 0).To4()
	}
	octet := nm.subnetCounter
	subnet := &net.IPNet{
		IP:   net.IPv4(base[0], base[1], octet, 0),
		Mask: net.IPv4Mask(255, 255, 255, 0),
	}

	// Prefer an operator-configured gateway only when it actually falls inside
	// the allocated /24; otherwise derive the first usable IP. A single configured
	// gateway cannot apply to every auto-allocated /24, so using it blindly would
	// place the gateway outside the subnet for most octets.
	gateway := net.IPv4(base[0], base[1], octet, 1)
	if nm.defaultGateway != nil && subnet.Contains(nm.defaultGateway) {
		gateway = nm.defaultGateway
	}

	return subnet, gateway.To4(), nil
}

// calculateDefaultGateway calculates the default gateway IP for a subnet.
//
// Returns the first usable IP address in the subnet (network address + 1).
func calculateDefaultGateway(subnet *net.IPNet) net.IP {
	// Get network address
	network := subnet.IP.Mask(subnet.Mask)

	// Calculate first usable IP (network + 1)
	gateway := make(net.IP, len(network))
	copy(gateway, network)

	// Increment the last byte
	for i := len(gateway) - 1; i >= 0; i-- {
		gateway[i]++
		if gateway[i] != 0 {
			break
		}
	}

	return gateway
}

// getNetworkName extracts the network name from options.
//
// Returns the network name if provided in options, or empty string.
func getNetworkName(options map[string]interface{}) string {
	if name, ok := options["com.docker.network.generic"].(map[string]interface{}); ok {
		if networkName, ok := name["name"].(string); ok {
			return networkName
		}
	}
	return ""
}

// deleteEndpointInternal removes an endpoint from a network (internal helper).
//
// This is called during network cleanup and assumes locks are already held.
func (nm *NetworkManager) deleteEndpointInternal(network *I2PNetwork, endpointID string) error {
	endpoint, exists := network.Endpoints[endpointID]
	if !exists {
		return nil // Already deleted
	}

	log.Printf("Cleaning up endpoint %s on network %s", endpointID, network.ID)

	// Clean up I2P tunnels for this endpoint
	for _, tunnel := range endpoint.ClientTunnels {
		if err := network.TunnelManager.DestroyTunnel(tunnel.GetConfig().Name); err != nil {
			log.Printf("Warning: Failed to destroy client tunnel: %v", err)
		}
	}

	for _, tunnel := range endpoint.ServerTunnels {
		if err := network.TunnelManager.DestroyTunnel(tunnel.GetConfig().Name); err != nil {
			log.Printf("Warning: Failed to destroy server tunnel: %v", err)
		}
	}

	// Clean up container session if this was the last endpoint for the container
	if endpoint.ContainerID != "" {
		hasOtherEndpoints := false
		for _, ep := range network.Endpoints {
			if ep.ContainerID == endpoint.ContainerID && ep.ID != endpointID {
				hasOtherEndpoints = true
				break
			}
		}

		if !hasOtherEndpoints {
			if err := network.TunnelManager.DestroyContainerSession(endpoint.ContainerID); err != nil {
				log.Printf("Warning: Failed to destroy container session: %v", err)
			}
		}
	}

	// Release IP address
	if endpoint.IPAddress != nil {
		network.IPAllocator.ReleaseIP(endpoint.IPAddress)
	}

	// Remove endpoint
	delete(network.Endpoints, endpointID)

	return nil
}

// parseNetworkExposureConfig extracts exposure configuration from network options.
//
// This function parses Docker network creation options to determine:
// - Default exposure type for containers on this network
// - Whether IP-based exposure is allowed
//
// Configuration options:
//   - i2p.exposure.default: "i2p" or "ip" (default: "i2p")
//   - i2p.exposure.allow_ip: "true" or "false" (default: "true")
func parseNetworkExposureConfig(options map[string]interface{}) service.NetworkExposureConfig {
	config := service.NetworkExposureConfig{
		DefaultExposureType: service.ExposureTypeI2P, // Default to I2P exposure
		AllowIPExposure:     true,                    // Allow IP exposure by default
	}

	if options == nil {
		return config
	}

	// Check for default exposure mode setting
	if exposureMode, ok := options["i2p.exposure.default"]; ok {
		if mode, ok := exposureMode.(string); ok {
			// Only change default if explicitly set to "ip"
			if mode == "ip" {
				config.DefaultExposureType = service.ExposureTypeIP
				log.Printf("Network default exposure type set to IP")
			}
		}
	}

	// Check for IP exposure permission setting (support both long and short form)
	if allowIP, ok := options["i2p.exposure.allow_ip"]; ok {
		if allow, ok := allowIP.(string); ok {
			config.AllowIPExposure = (allow == "true" || allow == "1" || allow == "yes")
			log.Printf("Network IP exposure allowed: %v", config.AllowIPExposure)
		}
	} else if allowIP, ok := options["allow_ip"]; ok {
		if allow, ok := allowIP.(string); ok {
			config.AllowIPExposure = (allow == "true" || allow == "1" || allow == "yes")
			log.Printf("Network IP exposure allowed: %v (short-form key)", config.AllowIPExposure)
		}
	}

	return config
}

// parseFilterConfig extracts traffic filter configuration from network options.
//
// This function parses Docker network creation options to configure traffic filtering:
// - i2p.filter.mode: "allowlist", "blocklist", or "disabled" (default: "blocklist")
// - i2p.filter.allowlist: comma-separated list of allowed I2P destinations
// - i2p.filter.blocklist: comma-separated list of blocked I2P destinations
//
// The filter configuration is applied when the network is created. If the proxy
// manager is already running from a previous network, the filter config is updated.
func parseFilterConfig(options map[string]interface{}) *proxy.FilterConfig {
	config := proxy.DefaultFilterConfig()

	if options == nil {
		return config
	}

	// Parse filter mode
	if mode, ok := options["i2p.filter.mode"]; ok {
		if modeStr, ok := mode.(string); ok {
			switch strings.ToLower(modeStr) {
			case "allowlist":
				config.EnableAllowlist = true
				config.EnableBlocklist = false
				log.Printf("Network filter mode set to allowlist")
			case "blocklist":
				config.EnableAllowlist = false
				config.EnableBlocklist = true
				log.Printf("Network filter mode set to blocklist")
			case "disabled":
				config.EnableAllowlist = false
				config.EnableBlocklist = false
				log.Printf("Network filter mode disabled")
			default:
				log.Printf("Warning: Unknown filter mode '%s', using default blocklist mode", modeStr)
			}
		}
	}

	return config
}

// parseFilterDestinations extracts destination lists from network options.
//
// Returns two slices: allowlist destinations and blocklist destinations.
// Destinations can be comma-separated or provided as string slices.
func parseFilterDestinations(options map[string]interface{}) ([]string, []string) {
	var allowlist, blocklist []string

	if options == nil {
		return allowlist, blocklist
	}

	// Parse allowlist
	if allowlistOpt, ok := options["i2p.filter.allowlist"]; ok {
		switch v := allowlistOpt.(type) {
		case string:
			// Split comma-separated list
			for _, dest := range strings.Split(v, ",") {
				dest = strings.TrimSpace(dest)
				if dest != "" {
					allowlist = append(allowlist, dest)
				}
			}
		case []string:
			allowlist = v
		case []interface{}:
			for _, item := range v {
				if str, ok := item.(string); ok {
					allowlist = append(allowlist, strings.TrimSpace(str))
				}
			}
		}
	}

	// Parse blocklist
	if blocklistOpt, ok := options["i2p.filter.blocklist"]; ok {
		switch v := blocklistOpt.(type) {
		case string:
			// Split comma-separated list
			for _, dest := range strings.Split(v, ",") {
				dest = strings.TrimSpace(dest)
				if dest != "" {
					blocklist = append(blocklist, dest)
				}
			}
		case []string:
			blocklist = v
		case []interface{}:
			for _, item := range v {
				if str, ok := item.(string); ok {
					blocklist = append(blocklist, strings.TrimSpace(str))
				}
			}
		}
	}

	return allowlist, blocklist
}

// Shutdown gracefully shuts down the NetworkManager and all associated resources.
//
// This method should be called when the plugin is being stopped to ensure
// proper cleanup of all networks, proxy services, and I2P connections.
func (nm *NetworkManager) Shutdown() error {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	log.Printf("Shutting down NetworkManager...")

	// Stop proxy manager first
	if nm.proxyMgr.IsRunning() {
		if err := nm.proxyMgr.Stop(); err != nil {
			log.Printf("Warning: Failed to stop proxy manager during shutdown: %v", err)
		}
	}

	// Stop service exposure manager
	if err := nm.serviceMgr.Shutdown(); err != nil {
		log.Printf("Warning: Failed to shutdown service exposure manager: %v", err)
	}

	// Clean up all networks. Use the lock-free helper because we already hold
	// nm.mutex; calling the exported DeleteNetwork would re-acquire it and
	// deadlock (F-01). Snapshot the IDs first (without re-locking) because
	// deleteNetworkLocked mutates the map we are iterating.
	networkIDs := make([]string, 0, len(nm.networks))
	for networkID := range nm.networks {
		networkIDs = append(networkIDs, networkID)
	}
	for _, networkID := range networkIDs {
		if err := nm.deleteNetworkLocked(networkID); err != nil {
			log.Printf("Warning: Failed to delete network %s during shutdown: %v", networkID, err)
		}
	}

	log.Printf("NetworkManager shutdown complete")
	return nil
}

// ExposeServicesForEndpoint exposes services for a specific endpoint.
//
// This is a helper method to allow external callers (like ProgramExternalConnectivity)
// to expose services without direct access to the service manager.
func (nm *NetworkManager) ExposeServicesForEndpoint(containerID, networkID string, containerIP net.IP, ports []service.ExposedPort) ([]*service.Exposure, error) {
	return nm.serviceMgr.ExposeServices(containerID, networkID, containerIP, ports)
}
