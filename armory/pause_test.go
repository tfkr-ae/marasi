package armory

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/wordlist"
)

// gatedSender is a SendRequestFunc whose sends each wait for a release.
type gatedSender struct {
	entered chan string
	release chan struct{}
	mu      sync.Mutex
	sent    []string
}

func newGatedSender() *gatedSender {
	return &gatedSender{entered: make(chan string, 100), release: make(chan struct{}, 100)}
}

func (sender *gatedSender) send(ctx context.Context, raw string, _ uuid.UUID, _ bool) error {
	sender.entered <- raw
	select {
	case <-sender.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	sender.mu.Lock()
	sender.sent = append(sender.sent, raw)
	sender.mu.Unlock()
	return nil
}

func (sender *gatedSender) waitEntered(t *testing.T) string {
	t.Helper()
	select {
	case raw := <-sender.entered:
		return raw
	case <-time.After(5 * time.Second):
		t.Fatal("\nwanted:\na send to start\ngot:\ntimeout")
		return ""
	}
}

func (sender *gatedSender) assertNoSendStarts(t *testing.T) {
	t.Helper()
	select {
	case raw := <-sender.entered:
		t.Fatalf("\nwanted:\nno send while paused\ngot:\n%q", raw)
	case <-time.After(150 * time.Millisecond):
	}
}

// steppedWordlist is a wordlist whose every Scan waits for a step, so a test
// can pause a run before its producer reads the next entry.
type steppedWordlist struct {
	wordlist.Provider
	entries []string
	step    chan struct{}
}

func (words *steppedWordlist) Open(string) (wordlist.Iterator, error) {
	return &steppedIterator{words: words, index: -1}, nil
}

type steppedIterator struct {
	words *steppedWordlist
	index int
}

func (iterator *steppedIterator) Scan() bool {
	<-iterator.words.step
	iterator.index++
	return iterator.index < len(iterator.words.entries)
}

func (iterator *steppedIterator) Text() string { return iterator.words.entries[iterator.index] }
func (iterator *steppedIterator) Err() error   { return nil }
func (iterator *steppedIterator) Close() error { return nil }

func startPausableRun(t *testing.T, entries []string, sender SendRequestFunc) (*Manager, *domain.ArmoryRun, chan domain.ArmoryRun, *testExecutionRepository) {
	t.Helper()
	run := newTestArmoryRun(t)
	updates := make(chan domain.ArmoryRun, 10)
	repository := &testExecutionRepository{run: run, updates: updates}
	manager := &Manager{
		repository: repository,
		wordlists:  &testAttackWordlistProvider{entries: entries},
		sendFunc:   sender,
		activeRuns: make(map[uuid.UUID]*execution),
	}
	if err := manager.StartRun(run.ID); err != nil {
		t.Fatalf("starting run: %v", err)
	}
	if got := waitForRunUpdate(t, updates).Status; got != domain.ArmoryRunInProgress {
		t.Fatalf("\nwanted:\n%s\ngot:\n%s", domain.ArmoryRunInProgress, got)
	}
	return manager, run, updates, repository
}

func TestManager_PauseRun(t *testing.T) {
	t.Run("should stop new sends while paused and send the rest exactly once on resume", func(t *testing.T) {
		sender := newGatedSender()
		manager, run, updates, _ := startPausableRun(t, []string{"one", "two", "three", "four", "five"}, sender.send)

		inFlight := sender.waitEntered(t)
		if err := manager.PauseRun(run.ID); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if got := waitForRunUpdate(t, updates).Status; got != domain.ArmoryRunPaused {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", domain.ArmoryRunPaused, got)
		}
		sender.release <- struct{}{}
		sender.assertNoSendStarts(t)
		if !slices.Contains(manager.ActiveRunIDs(), run.ID) {
			t.Fatal("\nwanted:\npaused run active\ngot:\nnot active")
		}

		if err := manager.ResumeRun(run.ID); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if got := waitForRunUpdate(t, updates).Status; got != domain.ArmoryRunInProgress {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", domain.ArmoryRunInProgress, got)
		}
		for range 4 {
			sender.release <- struct{}{}
		}
		if got := waitForRunUpdate(t, updates).Status; got != domain.ArmoryRunCompleted {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", domain.ArmoryRunCompleted, got)
		}

		want := []string{
			"GET /?value=one HTTP/1.1\r\nHost: example.com\r\n\r\n",
			"GET /?value=two HTTP/1.1\r\nHost: example.com\r\n\r\n",
			"GET /?value=three HTTP/1.1\r\nHost: example.com\r\n\r\n",
			"GET /?value=four HTTP/1.1\r\nHost: example.com\r\n\r\n",
			"GET /?value=five HTTP/1.1\r\nHost: example.com\r\n\r\n",
		}
		if inFlight != want[0] {
			t.Fatalf("\nwanted:\n%q in flight\ngot:\n%q", want[0], inFlight)
		}
		sender.mu.Lock()
		got := slices.Clone(sender.sent)
		sender.mu.Unlock()
		if !slices.Equal(got, want) {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, got)
		}
	})

	t.Run("should render nothing and record no failed attempts while paused", func(t *testing.T) {
		words := &steppedWordlist{entries: []string{"abc", "def", "1"}, step: make(chan struct{}, 10)}
		run := newTestArmoryRun(t)
		run.TemplateSnapshot = grpcHead + "--- message ---\n1:VARINT @@1@@\n"
		run.TemplateFraming = "grpc"
		updates := make(chan domain.ArmoryRun, 10)
		repository := &testExecutionRepository{run: run, updates: updates}
		var sends sync.WaitGroup
		var mu sync.Mutex
		var sent int
		sends.Add(1)
		manager := &Manager{
			repository: repository,
			wordlists:  words,
			sendFunc: func(context.Context, string, uuid.UUID, bool) error {
				mu.Lock()
				sent++
				mu.Unlock()
				sends.Done()
				return nil
			},
			activeRuns: make(map[uuid.UUID]*execution),
		}
		if err := manager.StartRun(run.ID); err != nil {
			t.Fatalf("starting run: %v", err)
		}
		waitForRunUpdate(t, updates)
		if err := manager.PauseRun(run.ID); err != nil {
			t.Fatalf("pausing: %v", err)
		}
		waitForRunUpdate(t, updates)

		for range 4 {
			words.step <- struct{}{}
		}
		time.Sleep(150 * time.Millisecond)
		repository.mu.Lock()
		recorded := len(repository.failedAttempts)
		repository.mu.Unlock()
		mu.Lock()
		sentWhilePaused := sent
		mu.Unlock()
		if recorded != 0 || sentWhilePaused != 0 {
			t.Fatalf("\nwanted:\nno failed attempts and no sends while paused\ngot:\n%d failed attempts, %d sends", recorded, sentWhilePaused)
		}

		if err := manager.ResumeRun(run.ID); err != nil {
			t.Fatalf("resuming: %v", err)
		}
		waitForRunUpdate(t, updates)
		if got := waitForRunUpdate(t, updates).Status; got != domain.ArmoryRunCompleted {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", domain.ArmoryRunCompleted, got)
		}
		sends.Wait()
		repository.mu.Lock()
		defer repository.mu.Unlock()
		if len(repository.failedAttempts) != 2 {
			t.Fatalf("\nwanted:\n2 failed attempts after resume\ngot:\n%d", len(repository.failedAttempts))
		}
	})

	t.Run("should refuse to pause a run that is not in progress", func(t *testing.T) {
		sender := newGatedSender()
		manager, run, updates, _ := startPausableRun(t, []string{"one", "two"}, sender.send)
		sender.waitEntered(t)
		if err := manager.PauseRun(run.ID); err != nil {
			t.Fatalf("pausing: %v", err)
		}
		waitForRunUpdate(t, updates)

		if err := manager.PauseRun(run.ID); !errors.Is(err, ErrRunNotInProgress) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrRunNotInProgress, err)
		}
		unknown := uuid.New()
		if err := manager.PauseRun(unknown); !errors.Is(err, ErrRunNotInProgress) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrRunNotInProgress, err)
		}
		manager.Shutdown()
	})
}

func TestManager_ResumeRun(t *testing.T) {
	t.Run("should refuse to resume a run that is not paused", func(t *testing.T) {
		sender := newGatedSender()
		manager, run, _, _ := startPausableRun(t, []string{"one", "two"}, sender.send)
		sender.waitEntered(t)

		if err := manager.ResumeRun(run.ID); !errors.Is(err, ErrRunNotPaused) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrRunNotPaused, err)
		}
		if err := manager.ResumeRun(uuid.New()); !errors.Is(err, ErrRunNotPaused) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrRunNotPaused, err)
		}
		manager.Shutdown()
	})
}

func TestManager_PausedRunEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*Manager, uuid.UUID) error
	}{
		{"should end a paused run as cancelled when it is cancelled", func(manager *Manager, id uuid.UUID) error { return manager.CancelRun(id) }},
		{"should end a paused run as cancelled on shutdown", func(manager *Manager, _ uuid.UUID) error { manager.Shutdown(); return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := newGatedSender()
			manager, run, updates, _ := startPausableRun(t, []string{"one", "two", "three"}, sender.send)
			sender.waitEntered(t)
			if err := manager.PauseRun(run.ID); err != nil {
				t.Fatalf("pausing: %v", err)
			}
			waitForRunUpdate(t, updates)
			sender.release <- struct{}{}

			before := time.Now()
			if err := tc.stop(manager, run.ID); err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			ended := waitForRunUpdate(t, updates)
			if ended.Status != domain.ArmoryRunCancelled || ended.FinishedAt == nil || ended.FinishedAt.Before(before) {
				t.Fatalf("\nwanted:\ncancelled, finished after %v\ngot:\n%s, finished %v", before, ended.Status, ended.FinishedAt)
			}
			manager.Shutdown()
			if len(manager.ActiveRunIDs()) != 0 {
				t.Fatalf("\nwanted:\nno active runs\ngot:\n%v", manager.ActiveRunIDs())
			}
			sender.assertNoSendStarts(t)
			if err := manager.ResumeRun(run.ID); !errors.Is(err, ErrRunNotPaused) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrRunNotPaused, err)
			}
		})
	}
}

// failingStartRepository holds the in_progress write until released, then
// fails it, and reports every other status it is asked to store.
type failingStartRepository struct {
	*testExecutionRepository
	entered chan struct{}
	release chan struct{}
	stored  chan domain.ArmoryRunStatus
}

func (repository *failingStartRepository) UpdateArmoryRun(run *domain.ArmoryRun) error {
	if run.Status == domain.ArmoryRunInProgress {
		repository.entered <- struct{}{}
		<-repository.release
		return errors.New("disk full")
	}
	repository.stored <- run.Status
	return nil
}

func TestManager_PauseRunAnnounces(t *testing.T) {
	t.Run("should announce paused and in_progress before PauseRun and ResumeRun return", func(t *testing.T) {
		sender := newGatedSender()
		manager, run, _, _ := startPausableRun(t, []string{"one", "two"}, sender.send)
		var mu sync.Mutex
		var announced []domain.ArmoryRunStatus
		manager.SetRunUpdated(func(run *domain.ArmoryRun) {
			mu.Lock()
			announced = append(announced, run.Status)
			mu.Unlock()
		})
		sender.waitEntered(t)
		last := func() domain.ArmoryRunStatus {
			mu.Lock()
			defer mu.Unlock()
			if len(announced) == 0 {
				return ""
			}
			return announced[len(announced)-1]
		}

		if err := manager.PauseRun(run.ID); err != nil {
			t.Fatalf("pausing: %v", err)
		}
		if got := last(); got != domain.ArmoryRunPaused {
			t.Fatalf("\nwanted:\n%s announced when PauseRun returns\ngot:\n%q", domain.ArmoryRunPaused, got)
		}
		if err := manager.ResumeRun(run.ID); err != nil {
			t.Fatalf("resuming: %v", err)
		}
		if got := last(); got != domain.ArmoryRunInProgress {
			t.Fatalf("\nwanted:\n%s announced when ResumeRun returns\ngot:\n%q", domain.ArmoryRunInProgress, got)
		}
		manager.Shutdown()
	})
}

func TestManager_PauseRunDuringFailedStart(t *testing.T) {
	t.Run("should refuse a pause that waited on a start whose in_progress write failed", func(t *testing.T) {
		run := newTestArmoryRun(t)
		repository := &failingStartRepository{
			testExecutionRepository: &testExecutionRepository{run: run},
			entered:                 make(chan struct{}, 1),
			release:                 make(chan struct{}),
			stored:                  make(chan domain.ArmoryRunStatus, 10),
		}
		manager := &Manager{
			repository: repository,
			wordlists:  &testAttackWordlistProvider{entries: []string{"one"}},
			sendFunc:   func(context.Context, string, uuid.UUID, bool) error { return nil },
			activeRuns: make(map[uuid.UUID]*execution),
		}

		started := make(chan error, 1)
		go func() { started <- manager.StartRun(run.ID) }()
		<-repository.entered
		paused := make(chan error, 1)
		go func() { paused <- manager.PauseRun(run.ID) }()
		// Let the pause find the run and wait on its state.
		time.Sleep(50 * time.Millisecond)

		// Holding mu keeps the failed start in activeRuns, so the pause
		// gets state before the start can clean up.
		manager.mu.Lock()
		close(repository.release)
		var pauseErr error
		pauseDone := false
		select {
		case pauseErr = <-paused:
			pauseDone = true
		case status := <-repository.stored:
			manager.mu.Unlock()
			t.Fatalf("\nwanted:\nno status stored for a run that never started\ngot:\n%s", status)
		case <-time.After(time.Second):
		}
		manager.mu.Unlock()

		if err := <-started; err == nil {
			t.Fatal("\nwanted:\nstart error\ngot:\nnil")
		}
		if !pauseDone {
			pauseErr = <-paused
		}
		if !errors.Is(pauseErr, ErrRunNotInProgress) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrRunNotInProgress, pauseErr)
		}
		select {
		case status := <-repository.stored:
			t.Fatalf("\nwanted:\nno status stored for a run that never started\ngot:\n%s", status)
		default:
		}
		if ids := manager.ActiveRunIDs(); len(ids) != 0 {
			t.Fatalf("\nwanted:\nno active runs\ngot:\n%v", ids)
		}
	})
}
