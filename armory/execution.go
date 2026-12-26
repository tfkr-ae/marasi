package armory

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/rawhttp"
)

const MaxConcurrent = 100

// newExecution validates a run and creates its runtime state.
func newExecution(run *domain.ArmoryRun, tmpl *armoryTemplate) (*execution, error) {
	if err := validateRun(run, tmpl); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &execution{
		run:        run,
		template:   tmpl,
		requests:   make(chan string, run.MaxConcurrent),
		ctx:        ctx,
		cancelFunc: cancel,
	}, nil
}

func validateRun(run *domain.ArmoryRun, tmpl *armoryTemplate) error {
	if run == nil {
		return errors.New("armory run is required")
	}

	if tmpl == nil {
		return errors.New("armory template is required")
	}

	if run.Status != domain.ArmoryRunDraft {
		return fmt.Errorf("armory run %s is not a draft", run.ID)
	}

	if run.MaxConcurrent < 1 {
		return errors.New("max concurrent must be positive")
	}
	if run.MaxConcurrent > MaxConcurrent {
		return fmt.Errorf("max concurrent cannot exceed %d", MaxConcurrent)
	}

	if tmpl.positionCount < 1 {
		return errors.New("armory template requires at least one payload position")
	}

	switch run.AttackType {
	case domain.ArmoryAttackHarpoon, domain.ArmoryAttackBroadside:
		if len(run.Wordlists) != 1 {
			return fmt.Errorf("%s requires exactly one wordlist", run.AttackType)
		}
	case domain.ArmoryAttackTandem, domain.ArmoryAttackMaelstrom:
		if len(run.Wordlists) != tmpl.positionCount {
			return fmt.Errorf("%s requires one wordlist per template position", run.AttackType)
		}
	default:
		return fmt.Errorf("unsupported armory attack type %q", run.AttackType)
	}

	raw, err := tmpl.render(nil)
	if err != nil {
		return err
	}
	if head, _, _ := splitHead(raw); rawhttp.IsHTTP2Text(head) {
		return validateH2Head(head)
	}
	updated, err := rawhttp.RecalculateContentLength([]byte(raw))
	if err != nil {
		return fmt.Errorf("invalid HTTP request: %w", err)
	}
	request, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(updated)))
	if err != nil {
		return fmt.Errorf("invalid HTTP request: %w", err)
	}
	request.Body.Close()
	if request.Host == "" {
		return rawhttp.ErrMissingHost
	}
	return nil
}

// validateH2Head checks a head in the HTTP/2 text form: METHOD target
// HTTP/2, then fields, one of them naming the origin.
func validateH2Head(head string) error {
	line, rest, _ := strings.Cut(head, "\n")
	if fields := strings.Fields(line); len(fields) != 3 {
		return fmt.Errorf("invalid HTTP request: the request line %q is not METHOD target HTTP/2", strings.TrimSpace(line))
	}
	hasHost := false
	for _, field := range strings.Split(rest, "\n") {
		field = strings.TrimSuffix(field, "\r")
		if field == "" {
			continue
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(field, ":"), ":")
		if !ok {
			return fmt.Errorf("invalid HTTP request: the field line %q has no colon", field)
		}
		// :authority is a pseudo-header and Host a field; :host is neither.
		origin := "host"
		if strings.HasPrefix(field, ":") {
			origin = "authority"
		}
		if strings.EqualFold(name, origin) && strings.TrimSpace(value) != "" {
			hasHost = true
		}
	}
	if hasHost {
		return nil
	}
	if target := strings.Fields(line)[1]; strings.Contains(target, "://") {
		return nil
	}
	return rawhttp.ErrMissingHost
}

// ValidateRun validates a draft without persisting or starting it.
func (manager *Manager) ValidateRun(run *domain.ArmoryRun) error {
	if run == nil {
		return errors.New("armory run is required")
	}
	tmpl, err := manager.parseTemplate(run.TemplateSnapshot, run.TemplateFraming)
	if err != nil {
		return err
	}
	return validateRun(run, tmpl)
}

// StartRun starts a persisted draft Armory run.
func (manager *Manager) StartRun(runID uuid.UUID) error {
	run, err := manager.repository.GetArmoryRun(runID)
	if err != nil {
		return err
	}

	tmpl, err := manager.parseTemplate(run.TemplateSnapshot, run.TemplateFraming)
	if err != nil {
		return err
	}

	execution, err := newExecution(run, tmpl)
	if err != nil {
		return err
	}

	manager.mu.Lock()
	if manager.closing {
		manager.mu.Unlock()
		execution.cancelFunc()
		return errors.New("armory manager is shutting down")
	}
	if _, exists := manager.activeRuns[runID]; exists {
		manager.mu.Unlock()
		execution.cancelFunc()
		return fmt.Errorf("armory run %s is already active", runID)
	}
	manager.activeRuns[runID] = execution
	manager.executions.Add(1)
	manager.mu.Unlock()

	startedAt := time.Now()
	execution.state.Lock()
	run.Status = domain.ArmoryRunInProgress
	run.StartedAt = &startedAt
	err = manager.updateRun(run)
	if err != nil {
		// Restored and cancelled under state, so a pause waiting on it
		// sees a draft that never ran and refuses.
		run.Status = domain.ArmoryRunDraft
		run.StartedAt = nil
		execution.cancelFunc()
		execution.state.Unlock()
		manager.removeExecution(execution)
		manager.executions.Done()
		return fmt.Errorf("starting armory run %s: %w", runID, err)
	}
	execution.state.Unlock()

	go manager.execute(execution)
	return nil
}

// execute produces and sends all requests for an Armory run.
func (manager *Manager) execute(execution *execution) {
	defer manager.executions.Done()
	for worker := 0; worker < execution.run.MaxConcurrent; worker++ {
		execution.wg.Add(1)
		go manager.executeWorker(execution)
	}

	err := manager.produce(execution)
	if err != nil {
		execution.cancelFunc()
	}

	close(execution.requests)
	execution.wg.Wait()

	// Under state, so a pause or resume either lands first or sees the
	// final status and refuses.
	execution.state.Lock()
	finishedAt := time.Now()
	execution.run.FinishedAt = &finishedAt
	switch {
	case errors.Is(err, context.Canceled):
		execution.run.Status = domain.ArmoryRunCancelled
	case err != nil:
		execution.run.Status = domain.ArmoryRunFailed
	case execution.ctx.Err() != nil:
		execution.run.Status = domain.ArmoryRunCancelled
	default:
		execution.run.Status = domain.ArmoryRunCompleted
	}
	execution.state.Unlock()

	manager.finishExecution(execution)
	execution.cancelFunc()
}

// produce selects the configured attack producer for an execution.
func (manager *Manager) produce(execution *execution) error {
	switch execution.run.AttackType {
	case domain.ArmoryAttackHarpoon:
		return manager.produceHarpoon(execution, execution.template, execution.run.Wordlists[0])
	case domain.ArmoryAttackBroadside:
		return manager.produceBroadside(execution, execution.template, execution.run.Wordlists[0])
	case domain.ArmoryAttackTandem:
		return manager.produceTandem(execution, execution.template, execution.run.Wordlists)
	case domain.ArmoryAttackMaelstrom:
		return manager.produceMaelstrom(execution, execution.template, execution.run.Wordlists)
	default:
		return fmt.Errorf("unsupported armory attack type %q", execution.run.AttackType)
	}
}

// executeWorker sends rendered requests until the queue closes or the execution stops.
func (manager *Manager) executeWorker(execution *execution) {
	defer execution.wg.Done()

	for {
		if execution.waitRunning() != nil {
			return
		}
		select {
		case raw, exists := <-execution.requests:
			if !exists {
				return
			}
			// A pause that lands while this worker waited for the queue
			// holds the request here, to be sent on resume.
			if execution.waitRunning() != nil {
				return
			}
			if err := manager.sendFunc(execution.ctx, raw, execution.run.ID, execution.run.UseHTTPS); err != nil {
				if execution.ctx.Err() != nil {
					return
				}
				log.Printf("sending armory request for run %s: %v", execution.run.ID, err)
			}
		case <-execution.ctx.Done():
			return
		}
	}
}

// finishWriteRetry waits before another attempt to store a finished run.
// Tests replace it so they can observe the run while the write is still failing.
var finishWriteRetry = func() { time.Sleep(50 * time.Millisecond) }

// finishExecution stores the finished status, then drops the run from activeRuns.
// A failed write leaves the run active and retries only the write.
func (manager *Manager) finishExecution(execution *execution) {
	for {
		manager.mu.Lock()
		if manager.activeRuns[execution.run.ID] != execution {
			manager.mu.Unlock()
			return
		}
		err := manager.repository.UpdateArmoryRun(execution.run)
		if err != nil {
			manager.mu.Unlock()
			log.Printf("writing armory run %s status: %v", execution.run.ID, err)
			finishWriteRetry()
			continue
		}
		delete(manager.activeRuns, execution.run.ID)
		callback := manager.runUpdated
		manager.mu.Unlock()
		if callback != nil {
			manager.readProgress(execution.run)
			callback(execution.run)
		}
		return
	}
}

// removeExecution removes an execution if it is still the active instance for its run.
func (manager *Manager) removeExecution(execution *execution) {
	manager.mu.Lock()
	if manager.activeRuns[execution.run.ID] == execution {
		delete(manager.activeRuns, execution.run.ID)
	}
	manager.mu.Unlock()
}
