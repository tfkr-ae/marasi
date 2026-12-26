package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

var errDisk = errors.New("disk I/O error")

// failingReads is a project whose pair, note and connection reads fail.
type failingReads struct {
	*db.Repository
	pairs, notes bool
}

func (r *failingReads) GetRequestResponseRow(id uuid.UUID) (*domain.RequestResponseRow, error) {
	if r.pairs {
		return nil, errDisk
	}
	return r.Repository.GetRequestResponseRow(id)
}

func (r *failingReads) GetMetadata(id uuid.UUID) (map[string]any, error) {
	if r.pairs {
		return nil, errDisk
	}
	return r.Repository.GetMetadata(id)
}

func (r *failingReads) GetNote(id uuid.UUID) (string, error) {
	if r.notes {
		return "", errDisk
	}
	return r.Repository.GetNote(id)
}

func (r *failingReads) ListNotes(*uuid.UUID, int) ([]*domain.RequestResponseSummary, *uuid.UUID, error) {
	return nil, nil, errDisk
}

func (r *failingReads) GetConnection(uuid.UUID) (*domain.WebSocketConnection, error) {
	return nil, errDisk
}

func (r *failingReads) GetConnectionByRequestID(uuid.UUID) (*domain.WebSocketConnection, error) {
	return nil, errDisk
}

func TestStorageFailuresAreNotNotFound(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, resource string) (*Server, *failingReads, string, uuid.UUID) {
		t.Helper()
		server, reporting, path := newReportingSQLiteControl(t, resource)
		reads := &failingReads{Repository: reporting.Repository}
		server.proxy.TrafficRepo, server.proxy.WebSocketRepo, server.proxy.StreamRepo = reads, reads, reads
		id := uuid.Must(uuid.NewV7())
		if err := reads.InsertRequest(&domain.ProxyRequest{ID: id, Method: "GET", Scheme: "http", Host: "example.test", Path: "/", Raw: []byte("GET / HTTP/1.1\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		return server, reads, path, id
	}

	t.Run("should answer 500 when the storage fails", func(t *testing.T) {
		server, reads, finding, id := setup(t, "finding")
		messageID := uuid.Must(uuid.NewV7())
		if err := reads.InsertStreamMessage(&domain.StreamMessage{ID: messageID, PairID: id, Direction: "request", Framing: "sse", Payload: []byte("x"), Metadata: map[string]any{}, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		reads.pairs = true
		link := fmt.Sprintf(`{"id":%q}`, id)
		for _, test := range []struct{ method, path, body string }{
			{"GET", "/traffic/" + id.String(), ""},
			{"GET", "/traffic/" + id.String() + "/request/joined", ""},
			{"GET", "/traffic/" + id.String() + "/metadata", ""},
			{"PUT", "/traffic/" + id.String() + "/metadata", "{}"},
			{"GET", "/traffic/" + id.String() + "/websocket", ""},
			{"GET", "/notes", ""},
			{"POST", finding + "/traffic", link},
			{"POST", "/finding", fmt.Sprintf(`{"title":"x","requests":[%q]}`, id)},
			{"POST", "/test-case", fmt.Sprintf(`{"title":"x","requests":[%q]}`, id)},
			{"GET", "/websocket/" + id.String(), ""},
			{"GET", "/websocket/" + id.String() + "/message", ""},
			{"POST", "/websocket/" + id.String() + "/close", `{"code":1000,"reason":""}`},
			{"POST", "/websocket/" + id.String() + "/inject", `{"direction":"client","opcode":1,"payload":"eA=="}`},
			{"GET", "/stream/" + id.String() + "/message/" + messageID.String(), ""},
		} {
			response := requestControlAPI(server, test.method, test.path, test.body)
			if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), "internal_server_error") {
				t.Errorf("%s %s\nwanted:\n500 internal_server_error\ngot:\n%d %s", test.method, test.path, response.Code, response.Body)
			}
		}
	})

	t.Run("should answer 500 when linking a pair to a test case fails to read it", func(t *testing.T) {
		server, reads, testCase, id := setup(t, "test-case")
		reads.pairs = true
		response := requestControlAPI(server, "POST", testCase+"/traffic", fmt.Sprintf(`{"id":%q}`, id))
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("\nwanted:\n500\ngot:\n%d %s", response.Code, response.Body)
		}
	})

	t.Run("should not store metadata when it cannot tell whether the pair has a note", func(t *testing.T) {
		server, reads, _, id := setup(t, "finding")
		if err := reads.UpdateNote(id, "kept"); err != nil {
			t.Fatal(err)
		}
		before, err := reads.GetMetadata(id)
		if err != nil {
			t.Fatal(err)
		}
		reads.notes = true
		response := requestControlAPI(server, "PUT", "/traffic/"+id.String()+"/metadata", `{"a":1}`)
		after, err := reads.GetMetadata(id)
		if err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusInternalServerError || !reflect.DeepEqual(before, after) {
			t.Fatalf("\nwanted:\n500 and metadata %v\ngot:\n%d and %v", before, response.Code, after)
		}
	})
}

// flakyJobs fails its first failures ListJobs calls, then lists every search
// index job complete.
type flakyJobs struct {
	jobRunner
	failures int
}

func (f *flakyJobs) ListJobs() ([]db.JobState, error) {
	if f.failures > 0 {
		f.failures--
		return nil, errDisk
	}
	var states []db.JobState
	for _, name := range domain.SearchIndexJobs {
		states = append(states, db.JobState{Name: name, Complete: true})
	}
	return states, nil
}

func TestCompletesSearchIndex_RetriesAFailedRead(t *testing.T) {
	t.Parallel()

	t.Run("should report completion after a read that failed once", func(t *testing.T) {
		lifecycle, _, _ := newTestProjectLifecycle(t)
		if !lifecycle.completesSearchIndex(context.Background(), "p", &flakyJobs{failures: 1}, domain.JobAnnotationIndex) {
			t.Fatal("\nwanted:\ntrue\ngot:\nfalse")
		}
	})

	t.Run("should stop retrying when the project closes", func(t *testing.T) {
		lifecycle, _, _ := newTestProjectLifecycle(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if lifecycle.completesSearchIndex(ctx, "p", &flakyJobs{failures: 1 << 30}, domain.JobAnnotationIndex) {
			t.Fatal("\nwanted:\nfalse\ngot:\ntrue")
		}
	})
}

func TestRebuildJob_ReadsTheStateBeforeASwitch(t *testing.T) {
	t.Parallel()

	t.Run("should hold off a project switch until the rebuilt job's state is read", func(t *testing.T) {
		_, lifecycle, _ := newIndexServer(t)
		openProjectPath(t, lifecycle, canonicalProjectPath(t, filepath.Join(t.TempDir(), "a.marasi")))
		other := canonicalProjectPath(t, filepath.Join(t.TempDir(), "b.marasi"))
		opened := make(chan error, 1)
		err := lifecycle.rebuildJob(domain.JobTrafficIndex, func(runner jobRunner) {
			go func() { opened <- lifecycle.Open(context.Background(), other) }()
			select {
			case <-opened:
				t.Error("the switch finished under the rebuild")
			case <-time.After(200 * time.Millisecond):
			}
			if _, err := runner.ListJobs(); err != nil {
				t.Errorf("reading the jobs: %v", err)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := <-opened; err != nil {
			t.Fatal(err)
		}
	})
}

// refusingSource is an extension repository that does not store source.
type refusingSource struct{ domain.ExtensionRepository }

func (refusingSource) UpdateExtensionLuaCodeByUUID(uuid.UUID, string) error { return errDisk }

func TestExtensionUpdate_KeepsTheOldStateWhenStoringFails(t *testing.T) {
	t.Parallel()

	t.Run("should run the source that is stored", func(t *testing.T) {
		repo, runtime := preparedWorkshop(t, `state = "stored"`)
		proxy := &marasi.Proxy{ExtensionRepo: refusingSource{repo}}
		proxy.Extensions = append(proxy.Extensions, runtime)
		server := newTestServer(proxy, func() {})
		response := requestControlAPI(server, "POST", "/extension/"+runtime.Data.ID.String(), `{"lua_content":"state = \"unstored\""}`)
		if response.Code != http.StatusInternalServerError || runtime.GetGlobal("state") != "stored" {
			t.Fatalf("\nwanted:\n500 and state stored\ngot:\n%d and state %v", response.Code, runtime.GetGlobal("state"))
		}
	})
}

func TestExtensionGUI_RefusesValuesJSONCannotHold(t *testing.T) {
	t.Parallel()

	t.Run("should raise an error and keep GET ui readable", func(t *testing.T) {
		server, _, runtime, _ := openExtensionEventServer(t)
		for _, call := range []string{`marasi.gui:update("bad", 0/0)`, `marasi.gui:render("main", {x = 1/0})`} {
			if err := runtime.ExecuteLua(call); err == nil || !strings.Contains(err.Error(), "unsupported value") {
				t.Errorf("%s\nwanted:\nan unsupported value error\ngot:\n%v", call, err)
			}
		}
		response := requestControlAPI(server, "GET", "/extension/"+runtime.Data.ID.String()+"/ui", "")
		if response.Code != http.StatusOK || !json.Valid(response.Body.Bytes()) {
			t.Fatalf("\nwanted:\n200 and JSON\ngot:\n%d %q", response.Code, response.Body)
		}
	})
}

func TestProjectWaits_HeldStreamMessage(t *testing.T) {
	t.Parallel()

	t.Run("should still count other work while a stream message is held", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		if status, body := f.post(t, "/checkpoint/stream-intercept", `{"stream_intercept":true}`); status != http.StatusOK {
			t.Fatalf("turning the switch on: %d %s", status, body)
		}
		body, sender := io.Pipe()
		defer sender.Close()
		f.call(t, body, -1)
		go func() { _, _ = sender.Write(grpcFrame([]byte{0x08, 0x01})) }()
		f.held(t, 1)

		lifecycle := &ProjectLifecycle{proxy: f.proxy, gate: newProjectGate()}
		release, _, err := lifecycle.gate.admit(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		work := 0
		for _, wait := range lifecycle.projectWaits() {
			if wait.Kind == "work" {
				work = wait.Count
			}
		}
		if work != 1 {
			t.Fatalf("\nwanted:\n1 other piece of work\ngot:\n%d", work)
		}
	})
}

func TestProtoFetch_RefusesAnOriginWithoutAHost(t *testing.T) {
	t.Parallel()

	t.Run("should refuse a port-only origin", func(t *testing.T) {
		response := requestControlAPI(newTestServer(&marasi.Proxy{}, func() {}), "POST", "/proto/schema/fetch", `{"origin":"http://:8080"}`)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "invalid_proto_fetch") {
			t.Fatalf("\nwanted:\n400 invalid_proto_fetch\ngot:\n%d %s", response.Code, response.Body)
		}
	})
}

func TestUpdateInstall_FinishedDuringTheCheck(t *testing.T) {
	t.Parallel()

	t.Run("should answer already_installed", func(t *testing.T) {
		github := newInstallGitHub(t)
		github.publish("18.10.2026", "new build 18.10.2026")
		target := installedBuildFile(t)
		other := newUpdateServer(t, t.TempDir(), target, "scratch", github)
		// Another install replaces the build while the check is in flight.
		var replaced atomic.Bool
		github.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if replaced.CompareAndSwap(false, true) {
				if err := os.WriteFile(target, []byte("another new build"), 0o755); err != nil {
					t.Error(err)
				}
			}
			github.serve(w, r)
		})
		response := requestControlAPI(other, http.MethodPost, "/update/install", "")
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"error":"already_installed"`) {
			t.Fatalf("\nwanted:\n409 already_installed\ngot:\n%d %s", response.Code, response.Body)
		}
	})
}
