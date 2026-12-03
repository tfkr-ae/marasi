package service

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	armorymanager "github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/wordlist"
)

// pauseArmoryRepository stores one run under one template, so the run
// list reads it too.
type pauseArmoryRepository struct {
	statusEventArmoryRepository
}

func (repo *pauseArmoryRepository) GetArmoryTemplates() ([]*domain.ArmoryTemplate, error) {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	return []*domain.ArmoryTemplate{{ID: repo.run.TemplateID}}, nil
}

func (repo *pauseArmoryRepository) GetArmoryRuns(templateID uuid.UUID) ([]*domain.ArmoryRun, error) {
	run, err := repo.GetArmoryRun(repo.run.ID)
	if err != nil || run == nil || run.TemplateID != templateID {
		return nil, err
	}
	return []*domain.ArmoryRun{run}, nil
}

func TestArmoryRunPauseControlAPI(t *testing.T) {
	t.Parallel()

	templateID := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
	runID := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")
	repo := &pauseArmoryRepository{statusEventArmoryRepository{run: testServiceArmoryRun(runID, templateID, time.Now())}}
	repo.run.MaxConcurrent = 1
	configDir := t.TempDir()
	wordlists, err := wordlist.NewManager(configDir)
	if err != nil {
		t.Fatalf("creating wordlist manager: %v", err)
	}
	if err := os.WriteFile(configDir+"/wordlists/passwords.txt", []byte("one\ntwo\nthree\n"), 0600); err != nil {
		t.Fatalf("writing wordlist: %v", err)
	}
	entered := make(chan struct{}, 10)
	manager, err := armorymanager.NewManager(repo, wordlists, func(ctx context.Context, _ string, _ uuid.UUID, _ bool) error {
		entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	if err != nil {
		t.Fatalf("creating Armory manager: %v", err)
	}
	t.Cleanup(manager.Shutdown)
	server := newTestServer(&marasi.Proxy{Armory: manager}, func() {})
	manager.SetRunUpdated(func(run *domain.ArmoryRun) {
		server.events.publish("armory.run.updated", armoryRunFromDomain(run))
	})
	subscriber := server.events.subscribe()
	defer server.events.unsubscribe(subscriber)
	path := "/armory/run/" + runID.String()
	missing := "/armory/run/" + uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645999").String()

	status := func(response interface{ Bytes() []byte }) domain.ArmoryRunStatus {
		t.Helper()
		var run armoryRun
		if err := json.Unmarshal(response.Bytes(), &run); err != nil {
			t.Fatalf("decoding run: %v", err)
		}
		return run.Status
	}
	expectEvent := func(want domain.ArmoryRunStatus) {
		t.Helper()
		event := waitForArmoryEvent(t, subscriber.events)
		if event.name != "armory.run.updated" || !strings.Contains(string(event.data), `"status":"`+string(want)+`"`) {
			t.Fatalf("\nwanted:\n%s armory.run.updated\ngot:\n%s %s", want, event.name, event.data)
		}
	}

	assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, path+"/pause", ""), http.StatusConflict, "{\"error\":\"run_not_in_progress\"}\n")
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, path+"/resume", ""), http.StatusConflict, "{\"error\":\"run_not_paused\"}\n")
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, missing+"/pause", ""), http.StatusNotFound, "{\"error\":\"not_found\"}\n")
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, missing+"/resume", ""), http.StatusNotFound, "{\"error\":\"not_found\"}\n")

	if response := requestControlAPI(server, http.MethodPost, path+"/start", ""); response.Code != http.StatusOK {
		t.Fatalf("starting: %d %s", response.Code, response.Body.String())
	}
	expectEvent(domain.ArmoryRunInProgress)
	<-entered

	paused := requestControlAPI(server, http.MethodPost, path+"/pause", "")
	if paused.Code != http.StatusOK || status(paused.Body) != domain.ArmoryRunPaused {
		t.Fatalf("\nwanted:\n200 paused\ngot:\n%d %s", paused.Code, paused.Body.String())
	}
	select {
	case event := <-subscriber.events:
		if !strings.Contains(string(event.data), `"status":"paused"`) {
			t.Fatalf("\nwanted:\npaused event\ngot:\n%s", event.data)
		}
	default:
		t.Fatal("\nwanted:\nthe paused event published before pause returns\ngot:\nnone")
	}
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, path+"/pause", ""), http.StatusConflict, "{\"error\":\"run_not_in_progress\"}\n")
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodDelete, path, ""), http.StatusConflict, "{\"error\":\"run_active\"}\n")
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, path+"/start", ""), http.StatusConflict, "{\"error\":\"run_active\"}\n")

	list := requestControlAPI(server, http.MethodGet, "/armory/run?status=paused", "")
	var items armoryRunList
	decodeResponse(t, list, &items)
	if list.Code != http.StatusOK || len(items.Items) != 1 || items.Items[0].Status != domain.ArmoryRunPaused {
		t.Fatalf("\nwanted:\nthe paused run listed as paused\ngot:\n%d %s", list.Code, list.Body.String())
	}

	resumed := requestControlAPI(server, http.MethodPost, path+"/resume", "")
	if resumed.Code != http.StatusOK || status(resumed.Body) != domain.ArmoryRunInProgress {
		t.Fatalf("\nwanted:\n200 in_progress\ngot:\n%d %s", resumed.Code, resumed.Body.String())
	}
	expectEvent(domain.ArmoryRunInProgress)
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, path+"/resume", ""), http.StatusConflict, "{\"error\":\"run_not_paused\"}\n")

	if response := requestControlAPI(server, http.MethodPost, path+"/pause", ""); response.Code != http.StatusOK {
		t.Fatalf("pausing again: %d %s", response.Code, response.Body.String())
	}
	expectEvent(domain.ArmoryRunPaused)
	if response := requestControlAPI(server, http.MethodPost, path+"/cancel", ""); response.Code != http.StatusOK {
		t.Fatalf("cancelling: %d %s", response.Code, response.Body.String())
	}
	expectEvent(domain.ArmoryRunCancelled)
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, path+"/resume", ""), http.StatusConflict, "{\"error\":\"run_not_paused\"}\n")
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodPost, path+"/pause", ""), http.StatusConflict, "{\"error\":\"run_not_in_progress\"}\n")
}
