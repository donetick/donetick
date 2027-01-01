package realtime

import (
	"testing"

	chModel "donetick.com/core/internal/chore/model"
	uModel "donetick.com/core/internal/user/model"
	"github.com/stretchr/testify/require"
)

func TestSyncSignalAndLegacyConnections(t *testing.T) {
	live := NewConnection("live", 1, 2, nil, nil, nil)
	live.syncSignals = true
	legacy := NewConnection("legacy", 1, 2, nil, nil, nil)
	actor := &uModel.User{ID: 3, DisplayName: "Sam"}
	chore := &chModel.Chore{ID: 5, Name: "Laundry", CircleID: 1}
	note := "private"
	original := NewChoreCompletedEvent(chore, actor, &chModel.ChoreHistory{}, &note)
	require.True(t, live.SendEvent(original))
	require.True(t, legacy.SendEvent(original))
	signal := <-live.Send
	require.Equal(t, EventTypeSyncRequired, signal.Type)
	require.Equal(t, map[string]any{"action": EventTypeChoreCompleted, "actorId": 3, "actorName": "Sam", "taskName": "Laundry"}, signal.Data)
	require.Same(t, original, <-legacy.Send)
	require.Equal(t, EventTypeChoreCompleted, original.Type)
	require.Same(t, chore, original.Data.(*ChoreEventData).Chore)

	for _, event := range []*Event{NewChoreDeletedEvent(5, "revoked", 1, actor), NewSubtaskUpdatedEvent(5, 6, nil, actor, 1)} {
		require.True(t, live.SendEvent(event))
		got := <-live.Send
		require.Equal(t, EventTypeSyncRequired, got.Type)
		require.Equal(t, map[string]any{"action": event.Type}, got.Data)
	}
	project := NewProjectBoardUpdatedEvent(1, 4, actor)
	require.True(t, live.SendEvent(project))
	require.Same(t, project, <-live.Send)
}
