package realtime

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"donetick.com/core/config"
	chRepo "donetick.com/core/internal/chore/repo"
	"donetick.com/core/logging"
	"go.uber.org/zap"
)

// RealTimeService manages WebSocket connections and event broadcasting
type RealTimeService struct {
	config          *config.RealTimeConfig
	connectionPools map[int]*ConnectionPool // circleID -> ConnectionPool
	broadcaster     *EventBroadcaster
	mu              sync.RWMutex // guards connectionPools and started; taken before a pool's own lock
	ctx             context.Context
	cancel          context.CancelFunc
	logger          *zap.SugaredLogger
	started         bool
	eventsPublished atomic.Int64
}

// ServiceStats is a snapshot of real-time service metrics
type ServiceStats struct {
	ActiveConnections int64
	EventsPublished   int64
	CirclesActive     int64
}

// NewRealTimeService creates a new real-time service instance
func NewRealTimeService(cfg *config.Config, choreRepo *chRepo.ChoreRepository) *RealTimeService {
	// Validate configuration
	if err := validateConfig(&cfg.RealTimeConfig); err != nil {
		panic(fmt.Sprintf("Invalid real-time configuration: %v", err))
	}

	ctx, cancel := context.WithCancel(context.Background())

	service := &RealTimeService{
		config:          &cfg.RealTimeConfig,
		connectionPools: make(map[int]*ConnectionPool),
		ctx:             ctx,
		cancel:          cancel,
	}

	service.broadcaster = NewEventBroadcaster(service, cfg, choreRepo)

	return service
}

// Start initializes the real-time service
func (s *RealTimeService) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.started {
		return nil
	}

	s.logger = logging.FromContext(ctx)
	s.logger.Info("Starting real-time service")

	if !s.config.Enabled {
		s.logger.Info("Real-time service is disabled in configuration")
		return nil
	}

	// Start cleanup routine
	go s.cleanupRoutine()

	s.started = true
	s.logger.Infow("Real-time service started",
		"websocket_enabled", s.config.WebSocketEnabled,
		"max_connections", s.config.MaxConnections)

	return nil
}

// Stop gracefully shuts down the real-time service
func (s *RealTimeService) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.started {
		return nil
	}

	s.logger.Info("Stopping real-time service")

	// Cancel context to signal shutdown
	s.cancel()

	// Close all connection pools
	for circleID, pool := range s.connectionPools {
		pool.Close()
		delete(s.connectionPools, circleID)
	}

	s.started = false
	s.logger.Info("Real-time service stopped")

	return nil
}

// GetEventBroadcaster returns the event broadcaster
func (s *RealTimeService) GetEventBroadcaster() *EventBroadcaster {
	return s.broadcaster
}

// AddConnection adds a connection to its circle's pool, creating the pool if needed.
// It holds the service lock throughout, so cleanup cannot drop the still empty pool
// before the connection is in it.
func (s *RealTimeService) AddConnection(conn *Connection) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.started {
		return ErrServiceNotEnabled
	}
	pool, exists := s.connectionPools[conn.CircleID]
	if !exists {
		pool = NewConnectionPool(conn.CircleID, s.config)
		s.connectionPools[conn.CircleID] = pool
	}
	return pool.AddConnection(conn)
}

// RemoveConnection removes a connection from its circle's pool
func (s *RealTimeService) RemoveConnection(conn *Connection) {
	if pool := s.pool(conn.CircleID); pool != nil {
		pool.RemoveConnection(conn)
	}
}

// pool returns a circle's pool, or nil when nobody in the circle is connected.
func (s *RealTimeService) pool(circleID int) *ConnectionPool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.connectionPools[circleID]
}

// BroadcastToCircle sends an event to all connections in a specific circle
func (s *RealTimeService) BroadcastToCircle(circleID int, event *Event) {
	if pool := s.pool(circleID); pool != nil {
		pool.Broadcast(event)
		s.eventsPublished.Add(1)
	}
}

// BroadcastToUsers sends an event only to the listed users in a circle.
func (s *RealTimeService) BroadcastToUsers(circleID int, userIDs []int, event *Event) {
	pool := s.pool(circleID)
	if pool == nil {
		return
	}

	seen := make(map[int]struct{}, len(userIDs))
	for _, userID := range userIDs {
		if _, duplicate := seen[userID]; duplicate {
			continue
		}
		seen[userID] = struct{}{}
		pool.BroadcastToUser(userID, event)
	}
	s.eventsPublished.Add(1)
}

// GetStats returns current service statistics
func (s *RealTimeService) GetStats() ServiceStats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := ServiceStats{
		EventsPublished: s.eventsPublished.Load(),
		CirclesActive:   int64(len(s.connectionPools)),
	}
	for _, pool := range s.connectionPools {
		stats.ActiveConnections += int64(pool.GetConnectionCount())
	}
	return stats
}

// cleanupRoutine periodically cleans up stale connections
func (s *RealTimeService) cleanupRoutine() {
	ticker := time.NewTicker(s.config.CleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.performCleanup()
		}
	}
}

// performCleanup removes stale connections and empty pools
func (s *RealTimeService) performCleanup() {
	s.mu.Lock()
	defer s.mu.Unlock()

	for circleID, pool := range s.connectionPools {
		// Clean up stale connections in the pool
		pool.CleanupStaleConnections(s.config.StaleThreshold)

		// Remove empty pools
		if pool.IsEmpty() {
			pool.Close()
			delete(s.connectionPools, circleID)
		}
	}
}

// IsHealthy returns true if the service is running properly
func (s *RealTimeService) IsHealthy() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.started && s.config.Enabled
}

// validateConfig validates real-time service configuration
func validateConfig(cfg *config.RealTimeConfig) error {
	if cfg.MaxConnections <= 0 {
		return fmt.Errorf("maxConnections must be positive, got %d", cfg.MaxConnections)
	}

	if cfg.MaxConnectionsPerUser <= 0 {
		return fmt.Errorf("maxConnectionsPerUser must be positive, got %d", cfg.MaxConnectionsPerUser)
	}

	if cfg.MaxConnectionsPerUser > cfg.MaxConnections {
		return fmt.Errorf("maxConnectionsPerUser (%d) cannot exceed maxConnections (%d)",
			cfg.MaxConnectionsPerUser, cfg.MaxConnections)
	}

	if cfg.EventQueueSize <= 0 {
		return fmt.Errorf("eventQueueSize must be positive, got %d", cfg.EventQueueSize)
	}

	if cfg.CleanupInterval <= 0 {
		return fmt.Errorf("cleanupInterval must be positive, got %v", cfg.CleanupInterval)
	}

	if cfg.StaleThreshold <= 0 {
		return fmt.Errorf("staleThreshold must be positive, got %v", cfg.StaleThreshold)
	}

	if cfg.StaleThreshold <= cfg.CleanupInterval {
		return fmt.Errorf("staleThreshold (%v) should be greater than cleanupInterval (%v)",
			cfg.StaleThreshold, cfg.CleanupInterval)
	}

	return nil
}
