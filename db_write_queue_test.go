package marasi

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// stalledWebSocketRepository holds every InsertMessage until release closes,
// as a disk that stops answering would, and records the messages in the
// order they were written.
type stalledWebSocketRepository struct {
	domain.WebSocketRepository
	release chan struct{}

	mu      sync.Mutex
	written []uuid.UUID
}

func (repo *stalledWebSocketRepository) InsertMessage(message *domain.WebSocketMessage) error {
	<-repo.release
	repo.mu.Lock()
	defer repo.mu.Unlock()
	repo.written = append(repo.written, message.ID)
	return nil
}

func startStalledWriter(t *testing.T, budget int) (*Proxy, *stalledWebSocketRepository) {
	t.Helper()
	repo := &stalledWebSocketRepository{release: make(chan struct{})}
	proxy := &Proxy{
		WebSocketRepo:    repo,
		DBWriteChannel:   make(chan any, 10),
		writeQueueBudget: budget,
	}
	proxy.dbWriterStarted.Store(true)
	done := make(chan struct{})
	go func() {
		proxy.WriteToDB()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-repo.release:
		default:
			close(repo.release)
		}
		close(proxy.DBWriteChannel)
		<-done
	})
	return proxy, repo
}

func TestProxy_WriteToDBDoesNotHoldSendersWhileAWriteStalls(t *testing.T) {
	t.Parallel()

	proxy, repo := startStalledWriter(t, 0)

	// Far more than DBWriteChannel holds: with the writer stalled on the
	// first, a sender that waits for the database would block on the
	// eleventh or so and never finish.
	var sent []uuid.UUID
	sendsDone := make(chan struct{})
	go func() {
		defer close(sendsDone)
		for range 200 {
			message := &domain.WebSocketMessage{ID: uuid.New(), Payload: []byte("hello")}
			sent = append(sent, message.ID)
			proxy.DBWriteChannel <- message
		}
	}()
	select {
	case <-sendsDone:
	case <-time.After(10 * time.Second):
		t.Fatal("\nwanted:\nevery send to finish while the database write stalls\ngot:\nsenders blocked behind the stalled write")
	}

	close(repo.release)
	if err := proxy.flushDBWrites(); err != nil {
		t.Fatalf("flushing writes: %v", err)
	}

	repo.mu.Lock()
	defer repo.mu.Unlock()
	if len(repo.written) != len(sent) {
		t.Fatalf("\nwanted:\n%d messages written\ngot:\n%d", len(sent), len(repo.written))
	}
	for i := range sent {
		if repo.written[i] != sent[i] {
			t.Fatalf("\nwanted:\nmessage %d written in the order sent (%s)\ngot:\n%s", i, sent[i], repo.written[i])
		}
	}
}

func TestProxy_WriteToDBHoldsSendersOnceTheQueueBudgetIsSpent(t *testing.T) {
	t.Parallel()

	const payload = 1 << 20
	// Room for two queued messages besides the one being written.
	proxy, repo := startStalledWriter(t, 2*(payload+dbWriteItemOverhead))

	sends := make(chan struct{}, 100)
	go func() {
		for range 100 {
			proxy.DBWriteChannel <- &domain.WebSocketMessage{ID: uuid.New(), Payload: make([]byte, payload)}
			sends <- struct{}{}
		}
	}()

	// One in the stalled write, two in the queue, a full DBWriteChannel and
	// the receiver holding one more: then senders block.
	want := 1 + 2 + cap(proxy.DBWriteChannel) + 1
	for i := range want {
		select {
		case <-sends:
		case <-time.After(10 * time.Second):
			t.Fatalf("\nwanted:\n%d sends to finish within the budget\ngot:\n%d", want, i)
		}
	}
	select {
	case <-sends:
		t.Fatalf("\nwanted:\nsenders held once %d sends filled the budget and the channel\ngot:\nanother send finished", want)
	case <-time.After(200 * time.Millisecond):
	}

	close(repo.release)
	for i := want; i < 100; i++ {
		select {
		case <-sends:
		case <-time.After(10 * time.Second):
			t.Fatalf("\nwanted:\nsenders released once the writes went on\ngot:\n%d of 100 sends finished", i)
		}
	}
}
