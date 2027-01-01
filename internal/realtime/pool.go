package realtime

import (
	"sync"
	"sync/atomic"
	"time"

	"donetick.com/core/config"
)

// ConnectionPool manages WebSocket connections for a specific circle
type ConnectionPool struct {
	CircleID      int
	connections   map[string]*Connection
	userConns     map[int][]*Connection // userID -> connections
	mu            sync.RWMutex          // guards connections and userConns
	config        *config.RealTimeConfig
	totalMessages atomic.Int64
}

// NewConnectionPool creates a new connection pool for a circle
func NewConnectionPool(circleID int, config *config.RealTimeConfig) *ConnectionPool {
	return &ConnectionPool{
		CircleID:    circleID,
		connections: make(map[string]*Connection),
		userConns:   make(map[int][]*Connection),
		config:      config,
	}
}

// AddConnection adds a connection to the pool
func (p *ConnectionPool) AddConnection(conn *Connection) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Check max connections limit
	if len(p.connections) >= p.config.MaxConnections {
		return ErrMaxConnectionsReached
	}

	// Check per-user connection limit
	userConnections := p.userConns[conn.UserID]
	if len(userConnections) >= p.config.MaxConnectionsPerUser {
		return ErrUserMaxConnectionsReached
	}

	// Add connection
	p.connections[conn.ID] = conn
	p.userConns[conn.UserID] = append(p.userConns[conn.UserID], conn)

	return nil
}

// RemoveConnection removes a connection from the pool
func (p *ConnectionPool) RemoveConnection(conn *Connection) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Remove from connections map
	delete(p.connections, conn.ID)

	// Remove from user connections
	userConnections := p.userConns[conn.UserID]
	for i, userConn := range userConnections {
		if userConn.ID == conn.ID {
			// Remove from slice efficiently
			lastIdx := len(userConnections) - 1
			userConnections[i] = userConnections[lastIdx]
			userConnections[lastIdx] = nil // Prevent memory leak
			p.userConns[conn.UserID] = userConnections[:lastIdx]
			break
		}
	}

	// Clean up empty user connection slice to prevent memory accumulation
	if len(p.userConns[conn.UserID]) == 0 {
		delete(p.userConns, conn.UserID)
	}
}

// Broadcast sends an event to all connections in the pool
func (p *ConnectionPool) Broadcast(event *Event) {
	p.mu.RLock()
	connections := make([]*Connection, 0, len(p.connections))
	for _, conn := range p.connections {
		if !conn.IsClosed() {
			connections = append(connections, conn)
		}
	}
	p.mu.RUnlock()

	// Send to connections outside of the lock
	for _, conn := range connections {
		if conn.SendEvent(event) {
			p.totalMessages.Add(1)
		}
	}
}

// BroadcastToUser sends an event to all connections for a specific user
func (p *ConnectionPool) BroadcastToUser(userID int, event *Event) {
	p.mu.RLock()
	userConnections := make([]*Connection, len(p.userConns[userID]))
	copy(userConnections, p.userConns[userID])
	p.mu.RUnlock()

	for _, conn := range userConnections {
		if !conn.IsClosed() {
			if conn.SendEvent(event) {
				p.totalMessages.Add(1)
			}
		}
	}
}

// CleanupStaleConnections removes connections that haven't been active
func (p *ConnectionPool) CleanupStaleConnections(threshold time.Duration) {
	p.mu.RLock()
	staleConnections := make([]*Connection, 0)
	for _, conn := range p.connections {
		if conn.IsStale(threshold) {
			staleConnections = append(staleConnections, conn)
		}
	}
	p.mu.RUnlock()

	// Close stale connections
	for _, conn := range staleConnections {
		conn.Close()
		p.RemoveConnection(conn)
	}
}

// IsEmpty returns true if the pool has no active connections
func (p *ConnectionPool) IsEmpty() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.connections) == 0
}

// Close closes all connections in the pool
func (p *ConnectionPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, conn := range p.connections {
		conn.Close()
	}

	p.connections = make(map[string]*Connection)
	p.userConns = make(map[int][]*Connection)
}

// GetConnectionCount returns the number of active connections
func (p *ConnectionPool) GetConnectionCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.connections)
}

// GetUserCount returns the number of unique users connected
func (p *ConnectionPool) GetUserCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.userConns)
}
