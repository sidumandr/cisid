package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/sidumandr/cisid/pkg/models"
)

const (
	// outboxLogBytes bounds the log messages held for the server.
	outboxLogBytes = 8 << 20
	// logOverhead is what a log message counts for beyond its data.
	logOverhead = 2 << 10
	// outboxControl is the room kept for all other messages, so a full
	// load of logs never holds up a result.
	outboxControl = 512
)

// errOutboxFull is returned for a message there is no room for.
var errOutboxFull = errors.New("outbox full")

// queued is a message in the outbox and what it takes of the room for logs.
type queued struct {
	models.Message
	weight int64
}

// outbox holds messages for the server until it acknowledges them. It
// outlives individual connections: messages produced while disconnected,
// and messages sent on a connection that broke before they were
// acknowledged, are sent after reconnecting.
type outbox struct {
	// ch holds messages not yet sent, in order.
	ch chan queued

	// logs is the room for log messages; putLog waits for it.
	logBytes int64
	logs     *semaphore.Weighted
	// logMu makes numbering a log chunk and queueing it one step, so
	// chunks of steps that run side by side are sent in seq order.
	logMu sync.Mutex

	mu sync.Mutex
	// inflight holds sent, unacknowledged messages, ordered by ID.
	inflight []queued
	lastID   int64

	// pending counts queued plus unacknowledged messages.
	pending atomic.Int64
}

func newOutbox(logBytes int64) *outbox {
	return &outbox{
		ch:       make(chan queued, logBytes/logOverhead+outboxControl),
		logBytes: logBytes,
		logs:     semaphore.NewWeighted(logBytes),
	}
}

// putLog queues a log message of size bytes, waiting for room until ctx is
// done; past that it still queues the message if there is room. build is
// called once there is, to number and encode the message.
func (o *outbox) putLog(ctx context.Context, size int, build func() (models.Message, error)) error {
	weight := min(int64(size)+logOverhead, o.logBytes)
	if !o.logs.TryAcquire(weight) {
		if err := o.logs.Acquire(ctx, weight); err != nil {
			return fmt.Errorf("%w: %w", errOutboxFull, err)
		}
	}
	o.logMu.Lock()
	defer o.logMu.Unlock()
	msg, err := build()
	if err == nil {
		err = o.tryPut(queued{Message: msg, weight: weight})
	}
	if err != nil {
		o.logs.Release(weight)
	}
	return err
}

// tryPut queues a message without waiting for room.
func (o *outbox) tryPut(msg queued) error {
	o.pending.Add(1)
	select {
	case o.ch <- msg:
		return nil
	default:
		o.pending.Add(-1)
		return errOutboxFull
	}
}

// put queues msg, waiting for room until ctx is done.
func (o *outbox) put(ctx context.Context, msg models.Message) error {
	o.pending.Add(1)
	select {
	case o.ch <- queued{Message: msg}:
		return nil
	case <-ctx.Done():
		o.pending.Add(-1)
		return fmt.Errorf("queue %s message: %w", msg.Type, ctx.Err())
	}
}

// take numbers a message just read from ch and keeps it until it is
// acknowledged. Only the writer calls it, so IDs follow the send order.
func (o *outbox) take(msg queued) models.Message {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lastID++
	msg.ID = o.lastID
	o.inflight = append(o.inflight, msg)
	return msg.Message
}

// unacked returns the sent but unacknowledged messages, oldest first.
func (o *outbox) unacked() []models.Message {
	o.mu.Lock()
	defer o.mu.Unlock()
	return messages(o.inflight)
}

// ack forgets the messages with IDs up to and including id, which makes
// room for new ones, and returns them.
func (o *outbox) ack(id int64) []models.Message {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	var weight int64
	for n < len(o.inflight) && o.inflight[n].ID <= id {
		weight += o.inflight[n].weight
		n++
	}
	acked := messages(o.inflight[:n])
	o.inflight = slices.Delete(o.inflight, 0, n)
	o.pending.Add(-int64(n))
	o.logs.Release(weight)
	return acked
}

func messages(qs []queued) []models.Message {
	msgs := make([]models.Message, len(qs))
	for i, q := range qs {
		msgs[i] = q.Message
	}
	return msgs
}

// flush waits until every queued message has been acknowledged or ctx is done.
func (o *outbox) flush(ctx context.Context) error {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()

	for o.pending.Load() > 0 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("flush outbox, %d messages unacknowledged: %w", o.pending.Load(), ctx.Err())
		case <-tick.C:
		}
	}
	return nil
}
