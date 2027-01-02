package armory

import (
	"context"
	"errors"
	"fmt"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/wordlist"
)

// forEachPayload calls use with each payload of the wordlist called name, and
// stops at the first error.
func (manager *Manager) forEachPayload(name string, use func(payload string) error) error {
	iterator, err := manager.wordlists.Open(name)
	if err != nil {
		return fmt.Errorf("opening wordlist %s: %w", name, err)
	}

	for iterator.Scan() {
		if err := use(iterator.Text()); err != nil {
			iterator.Close()
			return err
		}
	}

	if err := iterator.Err(); err != nil {
		iterator.Close()
		return fmt.Errorf("reading wordlist %s: %w", name, err)
	}

	if err := iterator.Close(); err != nil {
		return fmt.Errorf("closing wordlist %s: %w", name, err)
	}
	return nil
}

// produceAttack queues every request of an attack on tmpl.
func (manager *Manager) produceAttack(execution *execution, tmpl *armoryTemplate, attack domain.ArmoryAttackType, wordlistNames []string) error {
	return manager.forEachPayloads(execution.ctx, attack, tmpl.allPositions(), wordlistNames, func(payloads map[int]string) error {
		return manager.queue(execution, tmpl, payloads)
	})
}

// forEachPayloads calls use with the payloads of each request an attack on
// positions makes, in the order a run sends them, and stops at the first
// error. Harpoon takes one shared wordlist or one for each position, broadside
// takes one wordlist, and tandem and maelstrom take one for each position. use
// must not keep the map. Both a run and the check of its URLs (ForEachHead) go
// through here, so they agree on what is sent.
func (manager *Manager) forEachPayloads(ctx context.Context, attack domain.ArmoryAttackType, positions []int, wordlistNames []string, use func(payloads map[int]string) error) error {
	if len(wordlistNames) == 0 {
		return fmt.Errorf("%s requires at least one wordlist", attack)
	}
	switch attack {
	case domain.ArmoryAttackHarpoon:
		return manager.forEachHarpoon(positions, wordlistNames, use)
	case domain.ArmoryAttackBroadside:
		return manager.forEachBroadside(positions, wordlistNames[0], use)
	case domain.ArmoryAttackTandem:
		return manager.forEachTandem(positions, wordlistNames, use)
	case domain.ArmoryAttackMaelstrom:
		return manager.forEachMaelstrom(ctx, positions, wordlistNames, use)
	default:
		return fmt.Errorf("unsupported armory attack type %q", attack)
	}
}

// forEachHarpoon targets each position in turn, using either one shared
// wordlist for every position or one wordlist per position.
func (manager *Manager) forEachHarpoon(positions []int, wordlistNames []string, use func(map[int]string) error) error {
	if len(wordlistNames) != 1 && len(wordlistNames) != len(positions) {
		return errors.New("harpoon requires either one wordlist or one wordlist per template position")
	}
	for index, position := range positions {
		wordlistName := wordlistNames[0]
		if len(wordlistNames) > 1 {
			wordlistName = wordlistNames[index]
		}
		if err := manager.forEachPayload(wordlistName, func(payload string) error {
			return use(map[int]string{position: payload})
		}); err != nil {
			return err
		}
	}
	return nil
}

// forEachBroadside applies each payload to every position.
func (manager *Manager) forEachBroadside(positions []int, wordlistName string, use func(map[int]string) error) error {
	payloads := make(map[int]string, len(positions))
	return manager.forEachPayload(wordlistName, func(payload string) error {
		for _, position := range positions {
			payloads[position] = payload
		}
		return use(payloads)
	})
}

// forEachTandem advances one wordlist per position together.
func (manager *Manager) forEachTandem(positions []int, wordlistNames []string, use func(map[int]string) error) error {
	iterators := make([]wordlist.Iterator, 0, len(wordlistNames))
	for _, name := range wordlistNames {
		iterator, err := manager.wordlists.Open(name)
		if err != nil {
			closeWordlistIterators(iterators, wordlistNames[:len(iterators)])
			return fmt.Errorf("opening wordlist %s: %w", name, err)
		}
		iterators = append(iterators, iterator)
	}

	payloads := make(map[int]string, len(iterators))
	for {
		complete := true
		for _, iterator := range iterators {
			if !iterator.Scan() {
				complete = false
			}
		}

		if !complete {
			for index, iterator := range iterators {
				if err := iterator.Err(); err != nil {
					closeWordlistIterators(iterators, wordlistNames)
					return fmt.Errorf("reading wordlist %s: %w", wordlistNames[index], err)
				}
			}
			return closeWordlistIterators(iterators, wordlistNames)
		}

		for index, iterator := range iterators {
			payloads[positions[index]] = iterator.Text()
		}

		if err := use(payloads); err != nil {
			closeWordlistIterators(iterators, wordlistNames)
			return err
		}
	}
}

// forEachMaelstrom makes every combination across the position wordlists.
func (manager *Manager) forEachMaelstrom(ctx context.Context, positions []int, wordlistNames []string, use func(map[int]string) error) error {
	payloads := make(map[int]string, len(wordlistNames))
	var generate func(index int) error
	generate = func(index int) error {
		if err := ctx.Err(); err != nil {
			return err
		}

		return manager.forEachPayload(wordlistNames[index], func(payload string) error {
			payloads[positions[index]] = payload
			if index < len(wordlistNames)-1 {
				return generate(index + 1)
			}
			return use(payloads)
		})
	}

	return generate(0)
}

// queue renders the request for payloads and queues it for the workers. A
// request whose messages do not encode is recorded as a failed attempt
// instead, and queue returns nil so the run goes on. Any other render
// error, a failed record or a stopped run ends the producer. While the run
// is paused, queue waits before it renders, and a pause waits for a render
// and record already under way.
func (manager *Manager) queue(execution *execution, tmpl *armoryTemplate, payloads map[int]string) error {
	if err := execution.readLockRunning(); err != nil {
		return err
	}
	raw, err := tmpl.render(payloads)
	var unsent *messageError
	if errors.As(err, &unsent) {
		err = manager.recordFailedAttempt(execution, payloads, unsent)
		execution.state.RUnlock()
		return err
	}
	execution.state.RUnlock()
	if err != nil {
		return err
	}
	select {
	case execution.requests <- raw:
		return nil
	case <-execution.ctx.Done():
		return execution.ctx.Err()
	}
}

// closeWordlistIterators closes each iterator and returns the first close error.
func closeWordlistIterators(iterators []wordlist.Iterator, wordlistNames []string) error {
	var firstErr error
	for index, iterator := range iterators {
		if err := iterator.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("closing wordlist %s: %w", wordlistNames[index], err)
		}
	}
	return firstErr
}
