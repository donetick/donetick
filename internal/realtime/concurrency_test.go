package realtime

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"donetick.com/core/config"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func newTestService(t *testing.T) *RealTimeService {
	t.Helper()
	cfg := &config.Config{RealTimeConfig: config.RealTimeConfig{
		Enabled: true, MaxConnections: 1000, MaxConnectionsPerUser: 1000, EventQueueSize: 1,
		CleanupInterval: time.Minute, StaleThreshold: time.Hour,
	}}
	service := NewRealTimeService(cfg, nil)
	require.NoError(t, service.Start(t.Context()))
	t.Cleanup(func() { _ = service.Stop() })
	return service
}

func newTestConnection(id string, circleID int) *Connection {
	return NewConnection(id, circleID, 1, nil, nil, zap.NewNop().Sugar())
}

// Connections come and go in every circle while cleanup drops empty pools. A
// connection that was added must stay reachable by broadcasts until it is removed.
func TestConnectionsSurviveConcurrentCleanup(t *testing.T) {
	service := newTestService(t)
	done := make(chan struct{})
	var cleanup, clients sync.WaitGroup
	cleanup.Add(1)
	go func() {
		defer cleanup.Done()
		for {
			select {
			case <-done:
				return
			default:
				service.performCleanup()
			}
		}
	}()
	for circleID := 1; circleID <= 8; circleID++ {
		clients.Add(1)
		go func() {
			defer clients.Done()
			for i := range 500 {
				conn := newTestConnection(fmt.Sprintf("%d-%d", circleID, i), circleID)
				if err := service.AddConnection(conn); err != nil {
					t.Errorf("add: %v", err)
					return
				}
				service.BroadcastToCircle(circleID, NewHeartbeatEvent(circleID))
				if len(conn.Send) != 1 {
					t.Errorf("circle %d: connection %d missed its broadcast", circleID, i)
				}
				service.RemoveConnection(conn)
				conn.Close()
			}
		}()
	}
	clients.Wait()
	close(done)
	cleanup.Wait()
	require.Zero(t, service.GetStats().ActiveConnections)
}

// A client too slow to drain its queue is disconnected, which its pumps notice
// through the closed channel.
func TestFullConnectionIsClosed(t *testing.T) {
	conn := newTestConnection("slow", 1)
	for range cap(conn.Send) {
		require.True(t, conn.SendEvent(NewHeartbeatEvent(1)))
	}
	require.False(t, conn.SendEvent(NewHeartbeatEvent(1)))
	require.True(t, conn.IsClosed())
	conn.Close() // Closing again is harmless.
	for range cap(conn.Send) {
		<-conn.Send
	}
	select {
	case _, open := <-conn.Send:
		require.False(t, open)
	default:
		t.Fatal("the queue was never closed")
	}
}
