package proxy

import (
	"fmt"
	"log"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"
)

// TrafficFilter provides comprehensive traffic filtering and monitoring for I2P networks.
//
// The filter implements allowlist/blocklist functionality, traffic analysis,
// and security monitoring to prevent traffic leaks and enforce access policies.
type TrafficFilter struct {
	// config holds the filter configuration
	config *FilterConfig
	// allowlist contains allowed I2P destinations
	allowlist map[string]bool
	// blocklist contains blocked I2P destinations
	blocklist map[string]bool
	// allowlistRegex contains pre-compiled regex patterns for allowlist wildcards
	allowlistRegex map[string]*regexp.Regexp
	// blocklistRegex contains pre-compiled regex patterns for blocklist wildcards
	blocklistRegex map[string]*regexp.Regexp
	// stats tracks traffic statistics
	stats *TrafficStats
	// mutex protects concurrent access to filter state
	mutex sync.RWMutex
}

// FilterConfig defines configuration for traffic filtering.
type FilterConfig struct {
	// EnableAllowlist enables allowlist-based filtering
	EnableAllowlist bool
	// EnableBlocklist enables blocklist-based filtering
	EnableBlocklist bool
	// LogTraffic enables detailed traffic logging
	LogTraffic bool
	// LogNonI2P enables logging of non-I2P traffic attempts
	LogNonI2P bool
	// MaxLogEntries limits the number of log entries to keep in memory
	MaxLogEntries int
	// StatsRetentionPeriod defines how long to keep traffic statistics
	StatsRetentionPeriod time.Duration
}

// DefaultFilterConfig returns a secure default filter configuration.
func DefaultFilterConfig() *FilterConfig {
	return &FilterConfig{
		EnableAllowlist:      false, // Disabled by default for ease of use
		EnableBlocklist:      true,  // Enable basic protection
		LogTraffic:           true,  // Enable traffic monitoring
		LogNonI2P:            true,  // Log potential leaks
		MaxLogEntries:        1000,  // Keep last 1000 entries
		StatsRetentionPeriod: 24 * time.Hour,
	}
}

// TrafficStats tracks network traffic statistics and security events.
type TrafficStats struct {
	// I2PConnectionsAllowed counts successful I2P connections
	I2PConnectionsAllowed int64
	// I2PConnectionsBlocked counts blocked I2P connections
	I2PConnectionsBlocked int64
	// NonI2PConnectionsBlocked counts blocked non-I2P connections
	NonI2PConnectionsBlocked int64
	// TotalBytesTransferred tracks total data volume
	TotalBytesTransferred int64
	// LastActivity records the timestamp of the last network activity
	LastActivity time.Time

	// Log ring buffer for recent traffic log entries. A fixed-size ring avoids
	// the O(n) slice shift that a "copy off the front" eviction performed on
	// every event once the buffer was full, which serialized the hot connection
	// path on stats.mutex (F-18). logRing has capacity == MaxLogEntries; logCount
	// is the number of valid entries (0..cap); logHead is the next write index.
	logRing  []TrafficLogEntry
	logCount int
	logHead  int

	// mutex protects concurrent access to stats
	mutex sync.RWMutex
}

// TrafficStatsSnapshot is a copy of TrafficStats without the mutex, safe for returning by value.
type TrafficStatsSnapshot struct {
	I2PConnectionsAllowed    int64
	I2PConnectionsBlocked    int64
	NonI2PConnectionsBlocked int64
	TotalBytesTransferred    int64
	LastActivity             time.Time
	LogEntries               []TrafficLogEntry
}

// TrafficLogEntry represents a single traffic event.
type TrafficLogEntry struct {
	// Timestamp when the event occurred
	Timestamp time.Time
	// Action taken (ALLOW, BLOCK, LOG)
	Action string
	// Protocol used (TCP, UDP)
	Protocol string
	// Source address
	Source string
	// Destination address
	Destination string
	// Reason for the action
	Reason string
	// BytesTransferred in this connection
	BytesTransferred int64
}

// NewTrafficFilter creates a new traffic filter with the given configuration.
func NewTrafficFilter(config *FilterConfig) *TrafficFilter {
	if config == nil {
		config = DefaultFilterConfig()
	}

	return &TrafficFilter{
		config:         config,
		allowlist:      make(map[string]bool),
		blocklist:      make(map[string]bool),
		allowlistRegex: make(map[string]*regexp.Regexp),
		blocklistRegex: make(map[string]*regexp.Regexp),
		stats: &TrafficStats{
			logRing: make([]TrafficLogEntry, config.MaxLogEntries),
		},
	}
}

// appendLogLocked adds an entry to the log ring buffer. The caller must hold
// stats.mutex. When full, the oldest entry is overwritten in O(1).
func (s *TrafficStats) appendLogLocked(entry TrafficLogEntry) {
	if cap(s.logRing) == 0 {
		return
	}
	s.logRing[s.logHead] = entry
	s.logHead = (s.logHead + 1) % cap(s.logRing)
	if s.logCount < cap(s.logRing) {
		s.logCount++
	}
}

// logsLocked returns the log entries in chronological order (oldest first). The
// caller must hold stats.mutex.
func (s *TrafficStats) logsLocked() []TrafficLogEntry {
	if cap(s.logRing) == 0 {
		return []TrafficLogEntry{}
	}
	out := make([]TrafficLogEntry, s.logCount)
	start := (s.logHead - s.logCount + cap(s.logRing)) % cap(s.logRing)
	for i := 0; i < s.logCount; i++ {
		out[i] = s.logRing[(start+i)%cap(s.logRing)]
	}
	return out
}

// resetLogsLocked clears the log ring buffer. The caller must hold stats.mutex.
func (s *TrafficStats) resetLogsLocked() {
	for i := range s.logRing {
		var zero TrafficLogEntry
		s.logRing[i] = zero
	}
	s.logCount = 0
	s.logHead = 0
}

// UpdateConfig updates the filter configuration.
//
// This allows changing filter modes (allowlist/blocklist enable/disable) at runtime.
// Note: Existing allowlist/blocklist entries are preserved.
func (tf *TrafficFilter) UpdateConfig(config *FilterConfig) {
	if config == nil {
		return
	}

	tf.mutex.Lock()
	defer tf.mutex.Unlock()

	tf.config = config

	if tf.config.LogTraffic {
		log.Printf("Updated traffic filter configuration: allowlist=%v, blocklist=%v",
			config.EnableAllowlist, config.EnableBlocklist)
	}
}

// GetConfig returns a copy of the current filter configuration.
func (tf *TrafficFilter) GetConfig() FilterConfig {
	tf.mutex.RLock()
	defer tf.mutex.RUnlock()

	return *tf.config
}

// addToFilterList is the shared implementation for AddToAllowlist and AddToBlocklist.
func (tf *TrafficFilter) addToFilterList(destination, listName string, list map[string]bool, regexMap map[string]*regexp.Regexp) error {
	if destination == "" {
		return fmt.Errorf("destination cannot be empty")
	}

	// Validate I2P destination format
	if !tf.isValidI2PDestination(destination) {
		return fmt.Errorf("invalid I2P destination format: %s", destination)
	}

	tf.mutex.Lock()
	defer tf.mutex.Unlock()

	destLower := strings.ToLower(destination)
	list[destLower] = true

	// Pre-compile regex pattern if this is a wildcard pattern
	if strings.Contains(destination, "*") {
		if regex, err := tf.compileWildcardPattern(destination); err == nil {
			regexMap[destLower] = regex
		} else {
			log.Printf("Warning: Failed to compile wildcard pattern %s: %v", destination, err)
		}
	}

	if tf.config.LogTraffic {
		log.Printf("Added destination to %s: %s", listName, destination)
	}

	return nil
}

// AddToAllowlist adds a destination to the allowlist.
//
// Destinations can be exact matches (example.i2p) or patterns (*.example.i2p).
// The allowlist takes precedence over the blocklist.
func (tf *TrafficFilter) AddToAllowlist(destination string) error {
	return tf.addToFilterList(destination, "allowlist", tf.allowlist, tf.allowlistRegex)
}

// AddToBlocklist adds a destination to the blocklist.
//
// Destinations can be exact matches (example.i2p) or patterns (*.example.i2p).
// The allowlist takes precedence over the blocklist.
func (tf *TrafficFilter) AddToBlocklist(destination string) error {
	return tf.addToFilterList(destination, "blocklist", tf.blocklist, tf.blocklistRegex)
}

// RemoveFromAllowlist removes a destination from the allowlist.
func (tf *TrafficFilter) RemoveFromAllowlist(destination string) {
	tf.mutex.Lock()
	defer tf.mutex.Unlock()

	destLower := strings.ToLower(destination)
	delete(tf.allowlist, destLower)
	delete(tf.allowlistRegex, destLower) // Also remove cached regex if exists

	if tf.config.LogTraffic {
		log.Printf("Removed destination from allowlist: %s", destination)
	}
}

// RemoveFromBlocklist removes a destination from the blocklist.
func (tf *TrafficFilter) RemoveFromBlocklist(destination string) {
	tf.mutex.Lock()
	defer tf.mutex.Unlock()

	destLower := strings.ToLower(destination)
	delete(tf.blocklist, destLower)
	delete(tf.blocklistRegex, destLower) // Also remove cached regex if exists

	if tf.config.LogTraffic {
		log.Printf("Removed destination from blocklist: %s", destination)
	}
}

// ShouldAllowConnection determines if a connection should be allowed based on filtering rules.
//
// This method checks the destination against allowlist/blocklist rules and
// returns the decision along with a reason for logging.
func (tf *TrafficFilter) ShouldAllowConnection(destination, protocol string) (bool, string) {
	tf.mutex.RLock()
	defer tf.mutex.RUnlock()

	// Normalize destination for consistent matching
	dest := strings.ToLower(destination)

	// Extract hostname from destination (remove port if present)
	host, _, err := net.SplitHostPort(dest)
	if err != nil {
		// Destination might not have a port, use as-is
		host = dest
	}

	// Check if this is an I2P destination
	if !tf.isI2PDestination(host) {
		// Non-I2P traffic is always blocked
		reason := fmt.Sprintf("Non-I2P destination blocked: %s", host)
		tf.logTrafficEvent("BLOCK", protocol, "", dest, reason, 0)
		tf.incrementStat(func() { tf.stats.NonI2PConnectionsBlocked++ })
		return false, reason
	}

	// Check allowlist first (takes precedence)
	if tf.config.EnableAllowlist {
		if allowed := tf.matchesPattern(host, tf.allowlist, tf.allowlistRegex); allowed {
			reason := fmt.Sprintf("I2P destination allowed by allowlist: %s", host)
			tf.logTrafficEvent("ALLOW", protocol, "", dest, reason, 0)
			tf.incrementStat(func() { tf.stats.I2PConnectionsAllowed++ })
			return true, reason
		}
		// If allowlist is enabled but destination not found, block it
		reason := fmt.Sprintf("I2P destination not in allowlist: %s", host)
		tf.logTrafficEvent("BLOCK", protocol, "", dest, reason, 0)
		tf.incrementStat(func() { tf.stats.I2PConnectionsBlocked++ })
		return false, reason
	}

	// Check blocklist
	if tf.config.EnableBlocklist {
		if blocked := tf.matchesPattern(host, tf.blocklist, tf.blocklistRegex); blocked {
			reason := fmt.Sprintf("I2P destination blocked by blocklist: %s", host)
			tf.logTrafficEvent("BLOCK", protocol, "", dest, reason, 0)
			tf.incrementStat(func() { tf.stats.I2PConnectionsBlocked++ })
			return false, reason
		}
	}

	// Default: allow I2P traffic if not explicitly blocked
	reason := fmt.Sprintf("I2P destination allowed: %s", host)
	tf.logTrafficEvent("ALLOW", protocol, "", dest, reason, 0)
	tf.incrementStat(func() { tf.stats.I2PConnectionsAllowed++ })
	return true, reason
}

// LogConnection records a completed connection for traffic analysis.
//
// This method should be called when a connection completes to track
// bandwidth usage and connection patterns.
func (tf *TrafficFilter) LogConnection(source, destination, protocol string, bytesTransferred int64) {
	tf.mutex.Lock()
	defer tf.mutex.Unlock()

	// Update stats with proper mutex protection to prevent data races
	tf.incrementStat(func() {
		tf.stats.TotalBytesTransferred += bytesTransferred
		tf.stats.LastActivity = time.Now()
	})

	reason := fmt.Sprintf("Connection completed, %d bytes transferred", bytesTransferred)
	tf.logTrafficEvent("LOG", protocol, source, destination, reason, bytesTransferred)
}

// GetStats returns a snapshot of current traffic statistics.
func (tf *TrafficFilter) GetStats() TrafficStatsSnapshot {
	tf.stats.mutex.RLock()
	defer tf.stats.mutex.RUnlock()

	snapshot := TrafficStatsSnapshot{
		I2PConnectionsAllowed:    tf.stats.I2PConnectionsAllowed,
		I2PConnectionsBlocked:    tf.stats.I2PConnectionsBlocked,
		NonI2PConnectionsBlocked: tf.stats.NonI2PConnectionsBlocked,
		TotalBytesTransferred:    tf.stats.TotalBytesTransferred,
		LastActivity:             tf.stats.LastActivity,
		LogEntries:               tf.stats.logsLocked(),
	}

	return snapshot
}

// GetRecentLogs returns recent traffic log entries (most recent last).
func (tf *TrafficFilter) GetRecentLogs(limit int) []TrafficLogEntry {
	tf.stats.mutex.RLock()
	defer tf.stats.mutex.RUnlock()

	all := tf.stats.logsLocked()

	if limit <= 0 || limit > len(all) {
		limit = len(all)
	}

	// Return the most recent entries.
	start := len(all) - limit
	if start < 0 {
		start = 0
	}

	logs := make([]TrafficLogEntry, limit)
	copy(logs, all[start:])
	return logs
}

// ClearStats resets all traffic statistics and logs
func (tf *TrafficFilter) ClearStats() {
	tf.stats.mutex.Lock()
	defer tf.stats.mutex.Unlock()

	tf.stats.I2PConnectionsAllowed = 0
	tf.stats.I2PConnectionsBlocked = 0
	tf.stats.NonI2PConnectionsBlocked = 0
	tf.stats.TotalBytesTransferred = 0
	tf.stats.LastActivity = time.Time{}
	tf.stats.resetLogsLocked()

	// Create log entry directly without using logTrafficEvent to avoid deadlock
	logEntry := TrafficLogEntry{
		Timestamp:        time.Now(),
		Action:           "ADMIN",
		Protocol:         "SYSTEM",
		Source:           "localhost",
		Destination:      "*",
		Reason:           "Statistics cleared",
		BytesTransferred: 0,
	}
	tf.stats.appendLogLocked(logEntry)
} // GetAllowlist returns a copy of the current allowlist

func (tf *TrafficFilter) GetAllowlist() []string {
	tf.mutex.RLock()
	defer tf.mutex.RUnlock()

	result := make([]string, 0, len(tf.allowlist))
	for destination := range tf.allowlist {
		result = append(result, destination)
	}
	return result
}

// GetBlocklist returns a copy of the current blocklist
func (tf *TrafficFilter) GetBlocklist() []string {
	tf.mutex.RLock()
	defer tf.mutex.RUnlock()

	result := make([]string, 0, len(tf.blocklist))
	for destination := range tf.blocklist {
		result = append(result, destination)
	}
	return result
} // isValidI2PDestination validates that a destination follows I2P naming conventions.

func (tf *TrafficFilter) isValidI2PDestination(destination string) bool {
	// Allow wildcard patterns for allowlist/blocklist
	if strings.Contains(destination, "*") {
		return tf.isValidI2PPattern(destination)
	}

	return tf.isI2PDestination(destination)
}

// isValidI2PPattern validates wildcard patterns for I2P destinations.
func (tf *TrafficFilter) isValidI2PPattern(pattern string) bool {
	// Convert to lowercase for case-insensitive comparison
	pat := strings.ToLower(pattern)

	// Simple validation: must end with .i2p and contain valid characters
	if !strings.HasSuffix(pat, ".i2p") {
		return false
	}

	// Check for valid characters (alphanumeric, dash, dot, asterisk)
	validPattern := regexp.MustCompile(`^[a-zA-Z0-9\-.*]+\.i2p$`)
	return validPattern.MatchString(pat)
}

// isI2PDestination checks if a destination is a valid I2P address.
func (tf *TrafficFilter) isI2PDestination(destination string) bool {
	// Convert to lowercase for case-insensitive comparison
	dest := strings.ToLower(destination)

	// Check for .i2p domain
	if strings.HasSuffix(dest, ".i2p") {
		return true
	}

	// Check for base32 I2P address (52 characters ending in .b32.i2p)
	if strings.HasSuffix(dest, ".b32.i2p") && len(dest) == 60 {
		return true
	}

	return false
}

// matchesPattern checks if a destination matches any pattern in the given map.
// compileWildcardPattern converts a wildcard pattern to a compiled regex.
func (tf *TrafficFilter) compileWildcardPattern(pattern string) (*regexp.Regexp, error) {
	// Convert wildcard pattern to regex
	regexPattern := strings.ReplaceAll(regexp.QuoteMeta(pattern), "\\*", ".*")
	regexPattern = "^" + regexPattern + "$"
	return regexp.Compile(regexPattern)
}

// matchesPattern checks if a destination matches any pattern in the map.
// This optimized version uses pre-compiled regex patterns from the cache.
func (tf *TrafficFilter) matchesPattern(destination string, patterns map[string]bool, regexCache map[string]*regexp.Regexp) bool {
	// Check for exact match first
	if patterns[destination] {
		return true
	}

	// Check wildcard patterns using cached compiled regexes
	for pattern := range patterns {
		if tf.matchesWildcardCached(destination, pattern, regexCache) {
			return true
		}
	}

	return false
}

// matchesWildcardCached checks if a destination matches a wildcard pattern using cached regex.
func (tf *TrafficFilter) matchesWildcardCached(destination, pattern string, regexCache map[string]*regexp.Regexp) bool {
	// Simple exact match if no wildcard
	if !strings.Contains(pattern, "*") {
		return destination == pattern
	}

	// Use cached compiled regex if available
	if regex, exists := regexCache[pattern]; exists && regex != nil {
		return regex.MatchString(destination)
	}

	// Fallback: compile on-the-fly if not cached (shouldn't happen in normal operation)
	regex, err := tf.compileWildcardPattern(pattern)
	if err != nil {
		return false
	}

	return regex.MatchString(destination)
}

// logTrafficEvent adds a traffic event to the log.
func (tf *TrafficFilter) logTrafficEvent(action, protocol, source, destination, reason string, bytes int64) {
	if !tf.config.LogTraffic {
		return
	}

	entry := TrafficLogEntry{
		Timestamp:        time.Now(),
		Action:           action,
		Protocol:         protocol,
		Source:           source,
		Destination:      destination,
		Reason:           reason,
		BytesTransferred: bytes,
	}

	// Add to the stats log ring buffer (O(1) eviction of the oldest entry when
	// full, instead of an O(n) slice shift).
	tf.stats.mutex.Lock()
	tf.stats.appendLogLocked(entry)
	tf.stats.mutex.Unlock()

	// Log to system logger
	log.Printf("TRAFFIC %s: %s %s -> %s (%s)", action, protocol, source, destination, reason)
}

// incrementStat safely increments a statistic counter with proper mutex protection.
// This helper prevents data races when updating stats from methods that hold tf.mutex.
func (tf *TrafficFilter) incrementStat(incrementFunc func()) {
	tf.stats.mutex.Lock()
	incrementFunc()
	tf.stats.mutex.Unlock()
}
