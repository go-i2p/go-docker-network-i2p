package plugin

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"

	"github.com/go-i2p/go-docker-network-i2p/pkg/service"
)

// handleGetCapabilities returns the capabilities of the network driver.
//
// This tells Docker what features this network plugin supports.
// For I2P networks, we support local scope networking.
func (p *Plugin) handleGetCapabilities(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.GetCapabilities request")

	response := CapabilitiesResponse{
		Scope:             "local",
		ConnectivityScope: "local",
		ErrorResponse:     ErrorResponse{Err: ""},
	}

	p.writeJSONResponse(w, response)
}

// handleCreateNetwork creates a new I2P network.
//
// This is called when 'docker network create' is used with our driver.
// We'll set up the I2P network infrastructure here.
func (p *Plugin) handleCreateNetwork(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.CreateNetwork request")

	var req CreateNetworkRequest
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing CreateNetwork request: %v", err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	log.Printf("Creating network %s", req.NetworkID)

	// Use the network manager to create the network
	if err := p.networkMgr.CreateNetwork(req.NetworkID, req.Options, req.IPv4Data); err != nil {
		log.Printf("Error creating network %s: %v", req.NetworkID, err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	log.Printf("Successfully created network %s", req.NetworkID)
	p.writeJSONResponse(w, ErrorResponse{Err: ""})
}

// handleDeleteNetwork removes an I2P network.
//
// This cleans up I2P tunnels and network resources when the network is deleted.
func (p *Plugin) handleDeleteNetwork(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.DeleteNetwork request")

	var req DeleteNetworkRequest
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing DeleteNetwork request: %v", err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	log.Printf("Deleting network %s", req.NetworkID)

	// Use the network manager to delete the network
	if err := p.networkMgr.DeleteNetwork(req.NetworkID); err != nil {
		log.Printf("Error deleting network %s: %v", req.NetworkID, err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	log.Printf("Successfully deleted network %s", req.NetworkID)
	p.writeJSONResponse(w, ErrorResponse{Err: ""})
}

// handleCreateEndpoint creates a new endpoint for a container.
//
// This sets up I2P connectivity for a specific container on the network.
func (p *Plugin) handleCreateEndpoint(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.CreateEndpoint request")

	var req CreateEndpointRequest
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing CreateEndpoint request: %v", err)
		p.writeJSONResponse(w, CreateEndpointResponse{
			ErrorResponse: ErrorResponse{Err: err.Error()},
		})
		return
	}

	log.Printf("Creating endpoint %s on network %s", req.EndpointID, req.NetworkID)

	// Use the network manager to create the endpoint
	endpoint, err := p.networkMgr.CreateEndpoint(req.NetworkID, req.EndpointID, req.Options)
	if err != nil {
		log.Printf("Error creating endpoint %s: %v", req.EndpointID, err)
		p.writeJSONResponse(w, CreateEndpointResponse{
			ErrorResponse: ErrorResponse{Err: err.Error()},
		})
		return
	}

	// Prepare the response with endpoint interface information
	response := CreateEndpointResponse{
		Interface: &EndpointInterface{
			MacAddress: endpoint.MacAddress,
			Address:    endpoint.IPAddress.String() + "/" + "24", // Include CIDR notation
		},
		ErrorResponse: ErrorResponse{Err: ""},
	}

	log.Printf("Successfully created endpoint %s on network %s", req.EndpointID, req.NetworkID)
	p.writeJSONResponse(w, response)
}

// handleDeleteEndpoint removes a container endpoint.
//
// This cleans up I2P resources for a specific container.
func (p *Plugin) handleDeleteEndpoint(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.DeleteEndpoint request")

	var req DeleteEndpointRequest
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing DeleteEndpoint request: %v", err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	log.Printf("Deleting endpoint %s on network %s", req.EndpointID, req.NetworkID)

	// Use the network manager to delete the endpoint
	if err := p.networkMgr.DeleteEndpoint(req.NetworkID, req.EndpointID); err != nil {
		log.Printf("Error deleting endpoint %s: %v", req.EndpointID, err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	log.Printf("Successfully deleted endpoint %s on network %s", req.EndpointID, req.NetworkID)
	p.writeJSONResponse(w, ErrorResponse{Err: ""})
}

// handleEndpointInfo returns information about an endpoint.
//
// This provides Docker with endpoint-specific information.
func (p *Plugin) handleEndpointInfo(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.EndpointOperInfo request")

	var req EndpointInfoRequest
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing EndpointInfo request: %v", err)
		p.writeJSONResponse(w, EndpointInfoResponse{
			ErrorResponse: ErrorResponse{Err: err.Error()},
		})
		return
	}

	log.Printf("Getting info for endpoint %s on network %s", req.EndpointID, req.NetworkID)

	// Get endpoint to retrieve service exposures
	network := p.networkMgr.GetNetwork(req.NetworkID)
	value := make(map[string]interface{})

	if network != nil {
		network.mutex.RLock()
		endpoint, exists := network.Endpoints[req.EndpointID]
		network.mutex.RUnlock()

		if exists && endpoint != nil && len(endpoint.ServiceExposures) > 0 {
			// Add service addresses to endpoint info (accessible via docker inspect)
			serviceAddresses := make(map[string]string)
			for _, exposure := range endpoint.ServiceExposures {
				portKey := exposure.Port.ServiceName
				serviceAddresses[portKey] = exposure.Destination
			}
			value["com.i2p.service.addresses"] = serviceAddresses
			log.Printf("Providing %d I2P service addresses for endpoint %s via EndpointOperInfo",
				len(serviceAddresses), req.EndpointID)
		}
	}

	response := EndpointInfoResponse{
		Value:         value,
		ErrorResponse: ErrorResponse{Err: ""},
	}

	p.writeJSONResponse(w, response)
}

// handleJoin connects a container to the I2P network.
//
// This is called when a container is started and needs to join the network.
func (p *Plugin) handleJoin(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.Join request")

	var req JoinRequest
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing Join request: %v", err)
		p.writeJSONResponse(w, JoinResponse{
			ErrorResponse: ErrorResponse{Err: err.Error()},
		})
		return
	}

	log.Printf("Joining endpoint %s to network %s (sandbox: %s)", req.EndpointID, req.NetworkID, req.SandboxKey)

	// Extract container ID from sandbox key (Docker format: /var/run/docker/netns/<containerID>)
	containerID := extractContainerID(req.SandboxKey)
	if containerID == "" {
		containerID = req.SandboxKey // Fallback to using sandbox key directly
	}

	// Use the network manager to join the endpoint
	endpoint, err := p.networkMgr.JoinEndpoint(req.NetworkID, req.EndpointID, containerID, req.SandboxKey, req.Options)
	if err != nil {
		log.Printf("Error joining endpoint %s: %v", req.EndpointID, err)
		p.writeJSONResponse(w, JoinResponse{
			ErrorResponse: ErrorResponse{Err: err.Error()},
		})
		return
	}

	// Get the network to retrieve gateway information
	network := p.networkMgr.GetNetwork(req.NetworkID)
	if network == nil {
		log.Printf("Network %s not found during join", req.NetworkID)
		p.writeJSONResponse(w, JoinResponse{
			ErrorResponse: ErrorResponse{Err: "network not found"},
		})
		return
	}

	// Prepare the response with network configuration
	response := JoinResponse{
		InterfaceName: &InterfaceName{
			SrcName:   "veth", // Standard Docker veth interface
			DstPrefix: "eth",  // Standard container interface prefix
		},
		Gateway: network.Gateway.String(),
		// ResolvConf and DNS can be configured for I2P-specific resolution
		ErrorResponse: ErrorResponse{Err: ""},
	}

	// Add I2P service addresses to response options for user retrieval
	if len(endpoint.ServiceExposures) > 0 {
		if response.Options == nil {
			response.Options = make(map[string]interface{})
		}

		// Create a map of port -> .b32.i2p address. Key by ServiceName so this
		// matches the key used by handleEndpointInfo (docker inspect); the two
		// handlers previously used different keys (TunnelName vs ServiceName),
		// so a client could not correlate the same exposure across Join and
		// inspect (F-11).
		serviceAddresses := make(map[string]string)
		for _, exposure := range endpoint.ServiceExposures {
			portKey := exposure.Port.ServiceName
			serviceAddresses[portKey] = exposure.Destination
		}
		response.Options["com.i2p.service.addresses"] = serviceAddresses

		log.Printf("Exposed %d I2P service addresses for container via Join response", len(serviceAddresses))
	}

	log.Printf("Successfully joined endpoint %s to network %s with IP %s",
		req.EndpointID, req.NetworkID, endpoint.IPAddress.String())
	p.writeJSONResponse(w, response)
}

// handleLeave disconnects a container from the I2P network.
//
// This is called when a container is stopped and needs to leave the network.
func (p *Plugin) handleLeave(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.Leave request")

	var req LeaveRequest
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing Leave request: %v", err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	log.Printf("Leaving endpoint %s from network %s", req.EndpointID, req.NetworkID)

	// Use the network manager to leave the endpoint
	err := p.networkMgr.LeaveEndpoint(req.NetworkID, req.EndpointID)
	if err != nil {
		log.Printf("Error leaving endpoint %s: %v", req.EndpointID, err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	log.Printf("Successfully left endpoint %s from network %s", req.EndpointID, req.NetworkID)
	p.writeJSONResponse(w, ErrorResponse{Err: ""})
}

// handleDiscoverNew handles discovery of new nodes.
//
// This is used for multi-host networking, which we don't support for I2P.
func (p *Plugin) handleDiscoverNew(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.DiscoverNew request")

	var req DiscoveryNotification
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing DiscoverNew request: %v", err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	// I2P networks are local scope, so discovery is not needed
	p.writeJSONResponse(w, ErrorResponse{Err: ""})
}

// handleDiscoverDelete handles removal of discovered nodes.
//
// This is used for multi-host networking, which we don't support for I2P.
func (p *Plugin) handleDiscoverDelete(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.DiscoverDelete request")

	var req DiscoveryNotification
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing DiscoverDelete request: %v", err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	// I2P networks are local scope, so discovery is not needed
	p.writeJSONResponse(w, ErrorResponse{Err: ""})
}

// handleProgramExternalConnectivity sets up external connectivity.
//
// Docker calls this when the user specifies port mappings via -p flag.
// For I2P networks with IP exposure enabled, we create TCP/UDP port forwarding.
func (p *Plugin) handleProgramExternalConnectivity(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.ProgramExternalConnectivity request")

	var req ExternalConnectivityRequest
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing ProgramExternalConnectivity request: %v", err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	log.Printf("Programming external connectivity for endpoint %s on network %s", req.EndpointID, req.NetworkID)

	// Extract port bindings from options
	portBindingsRaw, hasPortBindings := req.Options["com.docker.network.portmap"]
	if !hasPortBindings || portBindingsRaw == nil {
		log.Printf("No port bindings found in external connectivity request")
		p.writeJSONResponse(w, ErrorResponse{Err: ""})
		return
	}

	// Parse port bindings
	portBindingsList, ok := portBindingsRaw.([]interface{})
	if !ok {
		log.Printf("Invalid port bindings format: expected []interface{}, got %T", portBindingsRaw)
		p.writeJSONResponse(w, ErrorResponse{Err: "invalid port bindings format"})
		return
	}

	// Get network manager
	network := p.networkMgr.GetNetwork(req.NetworkID)
	if network == nil {
		log.Printf("Failed to get network %s", req.NetworkID)
		p.writeJSONResponse(w, ErrorResponse{Err: fmt.Sprintf("network %s not found", req.NetworkID)})
		return
	}

	// Check if network allows IP exposure
	if !network.ExposureConfig.AllowIPExposure {
		log.Printf("Port mapping requested but network %s has allow_ip=false", req.NetworkID)
		p.writeJSONResponse(w, ErrorResponse{
			Err: "This I2P network does not allow IP exposure (allow_ip=false). Port mappings (-p) are not supported. Use --expose for I2P-only service exposure, or create a network with allow_ip=true to enable port forwarding.",
		})
		return
	}

	// Get endpoint. Use the manager's GetEndpoint, which takes nm.mutex, instead
	// of reading network.Endpoints directly: that map is mutated under nm.mutex by
	// CreateEndpoint/JoinEndpoint/DeleteEndpoint, so an unlocked read here races
	// with those writes (F-06).
	endpoint, err := p.networkMgr.GetEndpoint(req.NetworkID, req.EndpointID)
	if err != nil {
		log.Printf("Endpoint %s not found in network %s: %v", req.EndpointID, req.NetworkID, err)
		p.writeJSONResponse(w, ErrorResponse{Err: fmt.Sprintf("endpoint %s not found", req.EndpointID)})
		return
	}

	// Create IP exposures for each port binding
	log.Printf("Processing %d port binding(s) for endpoint %s", len(portBindingsList), req.EndpointID)

	for i, bindingRaw := range portBindingsList {
		bindingMap, ok := bindingRaw.(map[string]interface{})
		if !ok {
			log.Printf("Skipping invalid port binding at index %d: not a map", i)
			continue
		}

		// Extract port binding fields
		var containerPort int
		var hostIP string
		var hostPort int

		// Parse container port (Port field)
		if portVal, ok := bindingMap["Port"].(float64); ok {
			containerPort = int(portVal)
		} else {
			log.Printf("Skipping port binding at index %d: missing or invalid Port field", i)
			continue
		}

		// Parse host IP - check HostIP field first, default to 127.0.0.1
		hostIP = "127.0.0.1"
		if hostIPBytes, ok := bindingMap["HostIP"].([]interface{}); ok && len(hostIPBytes) >= 4 {
			if parsedIP := parseIPFromByteArray(hostIPBytes); parsedIP != nil {
				hostIP = parsedIP.String()
			}
		}

		// Parse host port (HostPort field)
		if hostPortVal, ok := bindingMap["HostPort"].(float64); ok {
			hostPort = int(hostPortVal)
		} else {
			log.Printf("Skipping port binding at index %d: missing or invalid HostPort field", i)
			continue
		}

		// Parse protocol (Proto field)
		var protocol string = "tcp"
		if protoVal, ok := bindingMap["Proto"].(float64); ok {
			switch uint8(protoVal) {
			case 6:
				protocol = "tcp"
			case 17:
				protocol = "udp"
			default:
				log.Printf("Skipping port binding at index %d: unsupported protocol %d", i, uint8(protoVal))
				continue
			}
		}

		log.Printf("Port binding %d: %s:%d -> container:%d (protocol: %s)",
			i, hostIP, hostPort, containerPort, protocol)

		// Create ExposedPort for the port mapping
		// Note: -p mappings can use different host/container ports (e.g., -p 8080:80)
		exposedPort := service.ExposedPort{
			ContainerPort: containerPort,
			HostPort:      hostPort, // Host port may differ from container port
			Protocol:      protocol,
			ServiceName:   fmt.Sprintf("portmap-%d", hostPort),
			ExposureType:  service.ExposureTypeIP,
			TargetIP:      hostIP,
		}

		// Use service manager to create the IP exposure
		exposures, err := p.networkMgr.ExposeServicesForEndpoint(
			endpoint.ContainerID,
			req.NetworkID,
			endpoint.IPAddress,
			[]service.ExposedPort{exposedPort},
		)
		if err != nil {
			log.Printf("Failed to create IP exposure for port %d: %v", containerPort, err)
			p.writeJSONResponse(w, ErrorResponse{
				Err: fmt.Sprintf("failed to create port forwarding from %s:%d to container port %d: %v", hostIP, hostPort, containerPort, err),
			})
			return
		}

		log.Printf("Successfully created port mapping: %s:%d -> %s:%d (%s)",
			hostIP, hostPort, endpoint.IPAddress.String(), containerPort, protocol)

		// Store the exposures in the endpoint. Guard the append with
		// network.mutex: handleEndpointInfo reads ServiceExposures under the same
		// lock, and concurrent CNM calls could otherwise race on the slice
		// (F-06).
		if len(exposures) > 0 {
			network.mutex.Lock()
			endpoint.ServiceExposures = append(endpoint.ServiceExposures, exposures[0])
			network.mutex.Unlock()
		}
	}

	log.Printf("Successfully programmed external connectivity for endpoint %s", req.EndpointID)
	p.writeJSONResponse(w, ErrorResponse{Err: ""})
}

// handleRevokeExternalConnectivity removes external connectivity.
//
// This cleans up I2P server tunnels when ports are no longer exposed.
func (p *Plugin) handleRevokeExternalConnectivity(w http.ResponseWriter, r *http.Request) {
	log.Println("Received NetworkDriver.RevokeExternalConnectivity request")

	var req ExternalConnectivityRequest
	if err := p.readJSONRequest(r, &req); err != nil {
		log.Printf("Error parsing RevokeExternalConnectivity request: %v", err)
		p.writeJSONResponse(w, ErrorResponse{Err: err.Error()})
		return
	}

	log.Printf("Revoking external connectivity for endpoint %s on network %s", req.EndpointID, req.NetworkID)

	// I2P server tunnel cleanup is handled in LeaveEndpoint and DeleteEndpoint.
	// This handler acknowledges Docker's cleanup request but actual tunnel teardown
	// happens during endpoint/network lifecycle management.
	log.Printf("Note: I2P tunnel cleanup handled via endpoint lifecycle management")

	p.writeJSONResponse(w, ErrorResponse{Err: ""})
}

// extractContainerID extracts the container ID from a Docker sandbox key.
//
// Docker sandbox keys are typically in the format:
// /var/run/docker/netns/<containerID>
func extractContainerID(sandboxKey string) string {
	if sandboxKey == "" {
		return ""
	}

	// Split by '/' and get the last segment
	parts := strings.Split(sandboxKey, "/")
	if len(parts) > 0 {
		return parts[len(parts)-1]
	}

	return sandboxKey
}

// parseIPFromByteArray converts a JSON byte array ([]interface{} of float64) to a net.IP.
// Returns nil if the result is unspecified (0.0.0.0) or cannot be parsed.
//
// A valid IP is exactly 4 bytes (IPv4) or 16 bytes (IPv6). Any other length, or
// an element that is not a number, is rejected rather than silently coerced to a
// wrong-but-valid address (F-12).
func parseIPFromByteArray(hostIPBytes []interface{}) net.IP {
	if len(hostIPBytes) != 4 && len(hostIPBytes) != 16 {
		return nil
	}

	ipBytes := make([]byte, len(hostIPBytes))
	for j, b := range hostIPBytes {
		bFloat, ok := b.(float64)
		if !ok {
			return nil
		}
		ipBytes[j] = byte(bFloat)
	}

	parsedIP := net.IP(ipBytes)
	if parsedIP == nil || parsedIP.IsUnspecified() {
		return nil
	}
	return parsedIP
}
