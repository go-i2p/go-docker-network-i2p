package proxy

import (
	"context"
	"fmt"
	"log"
	"net"
	"sync"

	"github.com/go-i2p/go-docker-network-i2p/pkg/i2p"
)

// IptablesChecker verifies iptables availability.
type IptablesChecker interface {
	IsAvailable() error
}

// Manager coordinates transparent I2P proxying for Docker networks.
//
// The Manager integrates traffic interception, SOCKS proxying, and DNS
// resolution to provide transparent I2P connectivity for Docker containers.
type Manager struct {
	// interceptor manages iptables rules for traffic interception
	interceptor *TrafficInterceptor
	// iptablesChecker verifies iptables availability (defaults to interceptor)
	iptablesChecker IptablesChecker
	// socksProxy handles SOCKS5 connections and I2P routing
	socksProxy *SOCKSProxy
	// dnsResolver provides DNS resolution for I2P domains
	dnsResolver *I2PDNSResolver
	// trafficFilter provides traffic filtering and monitoring
	trafficFilter *TrafficFilter
	// tunnelManager manages I2P tunnels
	tunnelManager *i2p.TunnelManager
	// config holds proxy configuration
	config *Config
	// ctx is the context for proxy operation
	ctx context.Context
	// cancel cancels the proxy context
	cancel context.CancelFunc
	// wg tracks running services
	wg sync.WaitGroup
}

// Config holds configuration for the proxy manager.
type Config struct {
	// ContainerSubnet is the subnet used by I2P containers
	ContainerSubnet *net.IPNet
	// SOCKSPort is the port for the SOCKS proxy
	SOCKSPort int
	// DNSPort is the port for the DNS resolver
	DNSPort int
	// SOCKSBindAddr is the address to bind the SOCKS proxy to
	SOCKSBindAddr string
	// DNSBindAddr is the address to bind the DNS resolver to
	DNSBindAddr string
}

// DefaultConfig returns a default proxy configuration.
func DefaultConfig(subnet *net.IPNet) *Config {
	return &Config{
		ContainerSubnet: subnet,
		SOCKSPort:       1080,
		DNSPort:         53,
		SOCKSBindAddr:   "127.0.0.1:1080",
		DNSBindAddr:     "127.0.0.1:53",
	}
}

// NewManager creates a new proxy manager with the given configuration.
//
// The proxy manager will use the provided tunnel manager for I2P connectivity
// and configure all proxy components according to the configuration.
func NewManager(config *Config, tunnelManager *i2p.TunnelManager) *Manager {
	ctx, cancel := context.WithCancel(context.Background())

	// Create shared traffic filter for all components
	trafficFilter := NewTrafficFilter(DefaultFilterConfig())

	interceptor := NewTrafficInterceptor(config.ContainerSubnet, config.SOCKSPort, config.DNSPort)
	socksProxy := NewSOCKSProxy(config.SOCKSBindAddr, tunnelManager)
	socksProxy.SetTrafficFilter(trafficFilter)
	dnsResolver := NewI2PDNSResolver(config.DNSBindAddr)

	return &Manager{
		interceptor:     interceptor,
		iptablesChecker: interceptor,
		socksProxy:      socksProxy,
		dnsResolver:     dnsResolver,
		trafficFilter:   trafficFilter,
		tunnelManager:   tunnelManager,
		config:          config,
		ctx:             ctx,
		cancel:          cancel,
	}
}

// Start begins all proxy services and sets up traffic interception.
//
// This method starts the SOCKS proxy, DNS resolver, and configures iptables
// rules for transparent traffic interception.
func (pm *Manager) Start() error {
	// Check if iptables is available
	if err := pm.interceptor.IsAvailable(); err != nil {
		return fmt.Errorf("iptables not available: %w", err)
	}

	// Start SOCKS proxy
	pm.wg.Add(1)
	go func() {
		defer pm.wg.Done()
		if err := pm.socksProxy.Start(); err != nil && err != context.Canceled {
			log.Printf("SOCKS proxy failed: %v", err)
		}
	}()

	// Start DNS resolver
	pm.wg.Add(1)
	go func() {
		defer pm.wg.Done()
		if err := pm.dnsResolver.Start(); err != nil && err != context.Canceled {
			log.Printf("DNS resolver failed: %v", err)
		}
	}()

	// Set up traffic interception
	if err := pm.interceptor.SetupInterception(); err != nil {
		pm.Stop()
		return fmt.Errorf("failed to set up traffic interception: %w", err)
	}

	return nil
}

// Stop gracefully shuts down all proxy services and cleans up iptables rules.
//
// This method stops all running services and removes the iptables rules
// that were set up for traffic interception.
func (pm *Manager) Stop() error {
	pm.cancel()

	var errors []string

	// Clean up traffic interception
	if err := pm.interceptor.CleanupInterception(); err != nil {
		errors = append(errors, fmt.Sprintf("iptables cleanup failed: %v", err))
	}

	// Stop SOCKS proxy
	if err := pm.socksProxy.Stop(); err != nil {
		errors = append(errors, fmt.Sprintf("SOCKS proxy stop failed: %v", err))
	}

	// Stop DNS resolver
	if err := pm.dnsResolver.Stop(); err != nil {
		errors = append(errors, fmt.Sprintf("DNS resolver stop failed: %v", err))
	}

	// Wait for all services to stop
	pm.wg.Wait()

	if len(errors) > 0 {
		return fmt.Errorf("proxy manager stop errors: %v", errors)
	}

	return nil
}

// IsRunning returns true if the proxy manager is currently running.
func (pm *Manager) IsRunning() bool {
	select {
	case <-pm.ctx.Done():
		return false
	default:
		return true
	}
}

// CheckIptablesAvailability verifies that iptables is available and usable.
//
// This method should be called before creating networks to enforce the security
// requirement that iptables must be available for traffic filtering.
// Returns an error if iptables is not available or cannot be used.
func (pm *Manager) CheckIptablesAvailability() error {
	return pm.iptablesChecker.IsAvailable()
}

// SetIptablesChecker overrides the default iptables checker.
// This is primarily useful for testing.
func (pm *Manager) SetIptablesChecker(checker IptablesChecker) {
	pm.iptablesChecker = checker
}

// GetConfig returns the current proxy configuration.
func (pm *Manager) GetConfig() *Config {
	return pm.config
}

// SetContainerSubnet updates the container subnet used by the traffic
// interceptor's iptables rules. It must be called before Start so the generated
// rules use the configured subnet.
func (pm *Manager) SetContainerSubnet(subnet *net.IPNet) {
	if subnet == nil {
		return
	}
	pm.config.ContainerSubnet = subnet
	pm.interceptor.containerSubnet = subnet
}

// GetTrafficFilter returns the traffic filter for configuration and monitoring.
func (pm *Manager) GetTrafficFilter() *TrafficFilter {
	return pm.trafficFilter
}

// UpdateFilterConfig updates the traffic filter configuration.
//
// This allows changing filter modes (allowlist/blocklist enable/disable) at runtime.
// Existing allowlist/blocklist entries are preserved.
func (pm *Manager) UpdateFilterConfig(config *FilterConfig) {
	if pm.trafficFilter != nil {
		pm.trafficFilter.UpdateConfig(config)
	}
}

// GetFilterConfig returns the current filter configuration.
func (pm *Manager) GetFilterConfig() FilterConfig {
	if pm.trafficFilter != nil {
		return pm.trafficFilter.GetConfig()
	}
	return *DefaultFilterConfig()
}

// AddToAllowlist adds a destination to the traffic filter allowlist.
func (pm *Manager) AddToAllowlist(destination string) error {
	return pm.trafficFilter.AddToAllowlist(destination)
}

// AddToBlocklist adds a destination to the traffic filter blocklist.
func (pm *Manager) AddToBlocklist(destination string) error {
	return pm.trafficFilter.AddToBlocklist(destination)
}

// RemoveFromAllowlist removes a destination from the allowlist.
func (pm *Manager) RemoveFromAllowlist(destination string) {
	pm.trafficFilter.RemoveFromAllowlist(destination)
}

// RemoveFromBlocklist removes a destination from the blocklist.
func (pm *Manager) RemoveFromBlocklist(destination string) {
	pm.trafficFilter.RemoveFromBlocklist(destination)
}

// GetTrafficStats returns current traffic statistics.
func (pm *Manager) GetTrafficStats() TrafficStatsSnapshot {
	return pm.trafficFilter.GetStats()
}

// GetRecentTrafficLogs returns recent traffic log entries.
func (pm *Manager) GetRecentTrafficLogs(limit int) []TrafficLogEntry {
	return pm.trafficFilter.GetRecentLogs(limit)
}

// ClearTrafficStats resets all traffic statistics and logs.
func (pm *Manager) ClearTrafficStats() {
	pm.trafficFilter.ClearStats()
}

// GetAllowlist returns the current allowlist
func (pm *Manager) GetAllowlist() []string {
	if pm.trafficFilter != nil {
		return pm.trafficFilter.GetAllowlist()
	}
	return []string{}
}

// GetBlocklist returns the current blocklist
func (pm *Manager) GetBlocklist() []string {
	if pm.trafficFilter != nil {
		return pm.trafficFilter.GetBlocklist()
	}
	return []string{}
}
