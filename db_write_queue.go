package marasi

import (
	"sync"

	"github.com/tfkr-ae/marasi/domain"
)

// dbWriteQueueBudget is how many bytes of queued writes the database writer
// holds in memory before it stops taking items off DBWriteChannel. Below it,
// a sender never waits for the database: a capture sent from a WebSocket
// relay or the request path returns at once however slow the disk is
// (docs/adr/2026-12-05-capture-does-not-wait-for-the-database.md). Above it,
// senders wait as DBWriteChannel fills, so a disk that stays slower than the
// traffic bounds memory rather than growing it.
const dbWriteQueueBudget = 256 << 20

// dbWriteItemOverhead is what each queued item counts toward the budget
// besides its payload, so many small items are bounded too.
const dbWriteItemOverhead = 512

// dbWriteQueue is the database writer's in-memory FIFO between
// DBWriteChannel and the repositories. One goroutine pushes, one pops.
type dbWriteQueue struct {
	budget int

	mu     sync.Mutex
	items  []queuedDBWrite
	bytes  int
	closed bool

	ready chan struct{} // signalled when an item arrives or the queue closes
	space chan struct{} // signalled when an item leaves
}

type queuedDBWrite struct {
	item any
	size int
}

func newDBWriteQueue(budget int) *dbWriteQueue {
	return &dbWriteQueue{
		budget: budget,
		ready:  make(chan struct{}, 1),
		space:  make(chan struct{}, 1),
	}
}

// push appends item, waiting while the queue is over budget. An empty queue
// takes any item, so one larger than the budget still goes through.
func (q *dbWriteQueue) push(item any) {
	size := dbWriteItemSize(item)
	q.mu.Lock()
	for len(q.items) > 0 && q.bytes+size > q.budget {
		q.mu.Unlock()
		<-q.space
		q.mu.Lock()
	}
	q.items = append(q.items, queuedDBWrite{item: item, size: size})
	q.bytes += size
	q.mu.Unlock()
	wake(q.ready)
}

// close marks that nothing more will be pushed.
func (q *dbWriteQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	wake(q.ready)
}

// pop takes the oldest item without waiting. ok is false when the queue is
// empty, and closed then reports whether it will stay empty.
func (q *dbWriteQueue) pop() (item any, ok, closed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil, false, q.closed
	}
	next := q.items[0]
	q.items[0] = queuedDBWrite{}
	q.items = q.items[1:]
	if len(q.items) == 0 {
		q.items = nil
	}
	q.bytes -= next.size
	wake(q.space)
	return next.item, true, false
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// dbWriteItemSize is what item counts toward the queue budget: its payload
// and stored text, and the overhead every item counts.
func dbWriteItemSize(item any) int {
	size := dbWriteItemOverhead
	switch item := item.(type) {
	case *domain.WebSocketMessage:
		size += len(item.Payload)
	case *domain.StreamMessage:
		size += len(item.Payload)
	case *domain.ProxyRequest:
		size += len(item.Raw) + len(item.Prettified)
	case *domain.ProxyResponse:
		size += len(item.Raw) + len(item.Prettified)
	}
	return size
}
