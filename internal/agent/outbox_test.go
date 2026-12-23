package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sidumandr/cisid/pkg/models"
)

func logMessage() (models.Message, error) {
	return models.Message{Type: models.MsgJobLog}, nil
}

func TestOutboxAck(t *testing.T) {
	o := newOutbox(outboxLogBytes)
	require.NoError(t, o.putLog(t.Context(), 10, logMessage))
	require.NoError(t, o.putLog(t.Context(), 10, logMessage))
	require.NoError(t, o.put(t.Context(), models.Message{Type: models.MsgJobResult}))
	for range 3 {
		o.take(<-o.ch)
	}
	assert.EqualValues(t, 3, o.pending.Load())

	acked := o.ack(2)
	assert.Len(t, acked, 2)
	assert.EqualValues(t, 1, o.pending.Load())
	assert.Equal(t, int64(3), o.unacked()[0].ID)

	assert.Empty(t, o.ack(2), "acks are cumulative and idempotent")
	assert.Len(t, o.ack(99), 1)
	assert.Zero(t, o.pending.Load())
	assert.True(t, o.logs.TryAcquire(outboxLogBytes), "acknowledged logs give all their room back")
}

// A full outbox holds a log back until the server has taken older ones; it
// never drops it.
func TestOutboxLogWaitsForRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutbox(2 * (logOverhead + 100))
		require.NoError(t, o.putLog(t.Context(), 100, logMessage))
		require.NoError(t, o.putLog(t.Context(), 100, logMessage))
		o.take(<-o.ch) // sent but unacknowledged still counts

		third := make(chan error, 1)
		go func() { third <- o.putLog(t.Context(), 100, logMessage) }()
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Empty(t, third, "still waiting")

		// Results and step changes are not held up by the logs.
		require.NoError(t, o.tryPut(queued{Message: models.Message{Type: models.MsgJobStep}}))
		require.NoError(t, o.put(t.Context(), models.Message{Type: models.MsgJobResult}))

		o.ack(1)
		require.NoError(t, <-third)
	})
}

func TestOutboxLogAfterTheStepIsStopped(t *testing.T) {
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	o := newOutbox(logOverhead + 100)
	require.NoError(t, o.putLog(stopped, 100, logMessage), "there is room, so its last words are kept")
	built := false
	err := o.putLog(stopped, 100, func() (models.Message, error) { built = true; return logMessage() })
	require.ErrorIs(t, err, errOutboxFull)
	assert.False(t, built, "a chunk that is not sent is not numbered")
	assert.EqualValues(t, 1, o.pending.Load())
}
