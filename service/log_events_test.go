package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func TestStoredProxyLogEvent(t *testing.T) {
	t.Parallel()

	lifecycle, proxy, dir := newTestProjectLifecycle(t)
	project := canonicalProjectPath(t, filepath.Join(dir, "events.marasi"))
	if err := lifecycle.Open(t.Context(), project); err != nil {
		t.Fatalf("opening project: %v", err)
	}

	callbackLogs := make(chan domain.Log, 1)
	proxy.OnLog = func(entry domain.Log) error {
		callbackLogs <- entry
		return nil
	}
	server := NewServer(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, lifecycle, func() {}, "test-version", "test-instance", project)
	reader := connectServiceEvents(t, server)

	startProxyDBWriter(t, proxy)

	if err := proxy.WriteLog("ERROR", "stored proxy log"); err != nil {
		t.Fatalf("queueing proxy log: %v", err)
	}
	event := nextHTTPServiceEvent(t, reader)
	if event.name != "log.added" {
		t.Fatalf("wanted log.added event, got %q", event.name)
	}
	eventData := event.data

	var callbackLog domain.Log
	select {
	case callbackLog = <-callbackLogs:
	case <-time.After(time.Second):
		t.Fatal("proxy's existing log callback did not run")
	}
	if callbackLog.Message != "stored proxy log" {
		t.Fatalf("wanted callback message %q, got %q", "stored proxy log", callbackLog.Message)
	}

	page := oneProxyLogPage(t, server)
	if page.Items[0].ID != callbackLog.ID {
		t.Fatalf("wanted stored callback log %s in page, got %+v", callbackLog.ID, page.Items)
	}
	assertProxyLogEventMatchesListItem(t, eventData, page.Items[0])
}

func TestProxyLogEventsFollowOpenProject(t *testing.T) {
	t.Parallel()

	lifecycle, proxy, dir := newTestProjectLifecycle(t)
	firstProject := canonicalProjectPath(t, filepath.Join(dir, "first.marasi"))
	secondProject := canonicalProjectPath(t, filepath.Join(dir, "second.marasi"))
	if err := lifecycle.Open(t.Context(), firstProject); err != nil {
		t.Fatalf("opening first project: %v", err)
	}
	oldLogID := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
	if err := proxy.LogRepo.InsertLog(&domain.Log{
		ID: oldLogID, Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Level: "INFO", Message: "old project log",
	}); err != nil {
		t.Fatalf("inserting old project log: %v", err)
	}

	server := NewServer(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, lifecycle, func() {}, "test-version", "test-instance", firstProject)
	reader := connectServiceEvents(t, server)
	if err := lifecycle.Open(t.Context(), secondProject); err != nil {
		t.Fatalf("opening second project: %v", err)
	}
	if event := nextHTTPServiceEvent(t, reader); event.name != "project.opened" {
		t.Fatalf("wanted project.opened after switch, got %q", event.name)
	}

	if response := requestControlAPI(server, http.MethodGet, "/logs", ""); response.Body.String() != "{\"items\":[],\"next_cursor\":null}\n" {
		t.Fatalf("wanted empty logs for new project, got %s", response.Body.String())
	}

	var instanceLog bytes.Buffer
	proxy.Logger = slog.New(slog.NewTextHandler(&instanceLog, nil))
	proxy.Logger.Info("instance operational line")
	installed := installAndApproveTestPackage(t, server, map[string]string{
		"manifest.json": `{"id":"tfkr/logger","name":"logger","version":"1.0.0"}`,
		"index.json":    `{"hooks":[],"routes":{"print_only":{},"store_proxy_log":{}}}`,
		"routes.lua": `return {
  print_only = function() print("extension print") return { ok = true } end,
  store_proxy_log = function() marasi:log("stored from Lua", "WARN") return { ok = true } end,
}`,
	})
	extensionID := installed.ID
	runtime := findExtensionRuntime(proxy, extensionID)
	if runtime == nil {
		t.Fatal("installed extension runtime missing")
	}
	if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+extensionID.String()+"/fn/print_only", `{}`); resp.Code != http.StatusOK {
		t.Fatalf("printing extension log: %d %s", resp.Code, resp.Body.String())
	}
	if logs := runtime.LogSnapshot(); len(logs) != 1 || logs[0].Text != "extension print" {
		t.Fatalf("extension print was not captured: %+v", logs)
	}
	if !strings.Contains(instanceLog.String(), "instance operational line") {
		t.Fatalf("instance log line was not written: %q", instanceLog.String())
	}
	if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+extensionID.String()+"/fn/store_proxy_log", `{}`); resp.Code != http.StatusOK {
		t.Fatalf("storing proxy log from extension: %d %s", resp.Code, resp.Body.String())
	}
	var event serviceEvent
	for {
		event = nextHTTPServiceEvent(t, reader)
		if event.name == "log.added" {
			break
		}
	}
	var added proxyLogResponse
	if err := json.Unmarshal(event.data, &added); err != nil {
		t.Fatalf("decoding log.added: %v", err)
	}
	if added.Message != "stored from Lua" || added.Level != "WARN" || added.ExtensionID == nil || *added.ExtensionID != extensionID {
		t.Fatalf("unexpected Lua log event: %+v", added)
	}
	page := oneProxyLogPage(t, server)
	if page.Items[0].ID != added.ID || page.Items[0].ExtensionID == nil || *page.Items[0].ExtensionID != extensionID {
		t.Fatalf("new project's stored Lua log missing or old log replayed: %+v", page.Items)
	}
	assertProxyLogEventMatchesListItem(t, event.data, page.Items[0])
}

func TestFailedProxyLogInsertDoesNotPublish(t *testing.T) {
	t.Parallel()

	lifecycle, proxy, dir := newTestProjectLifecycle(t)
	project := canonicalProjectPath(t, filepath.Join(dir, "failed.marasi"))
	if err := lifecycle.Open(t.Context(), project); err != nil {
		t.Fatalf("opening project: %v", err)
	}
	server := NewServer(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, lifecycle, func() {}, "test-version", "test-instance", project)
	reader := connectServiceEvents(t, server)
	callbackLogs := make(chan domain.Log, 1)
	proxy.OnLog = func(entry domain.Log) error {
		callbackLogs <- entry
		return nil
	}
	logRepository := &eventLogRepository{
		RepositoryProvider: failedLogInsertRepository{RepositoryProvider: lifecycle.open.resources.Repository},
		onStored:           lifecycle.publishLogAdded,
	}
	logRepository.startPublishing()
	proxy.LogRepo = logRepository
	startProxyDBWriter(t, proxy)
	if err := proxy.WriteLog("ERROR", "not stored"); err != nil {
		t.Fatalf("queueing proxy log: %v", err)
	}
	select {
	case <-callbackLogs:
	case <-time.After(time.Second):
		t.Fatal("proxy's existing log callback did not run")
	}
	proxy.LogRepo = lifecycle.open.resources.Repository
	if err := proxy.WriteLog("INFO", "stored after failure"); err != nil {
		t.Fatalf("queueing successful proxy log: %v", err)
	}
	event := nextHTTPServiceEvent(t, reader)
	if event.name != "log.added" {
		t.Fatalf("wanted successful log.added, got %s %s", event.name, event.data)
	}
	var added proxyLogResponse
	if err := json.Unmarshal(event.data, &added); err != nil {
		t.Fatalf("decoding successful proxy log event: %v", err)
	}
	if added.Message != "stored after failure" {
		t.Fatalf("failed insert was announced: %+v", added)
	}
	page := oneProxyLogPage(t, server)
	if page.Items[0].ID != added.ID {
		t.Fatalf("wanted only successful log %s in page, got %+v", added.ID, page.Items)
	}
}

type failedLogInsertRepository struct {
	marasi.RepositoryProvider
}

func (repository failedLogInsertRepository) InsertLog(*domain.Log) error {
	return errors.New("database unavailable")
}

func connectServiceEvents(t *testing.T, server *Server) *bufio.Reader {
	t.Helper()
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	stream, reader := connectEventStream(t, httpServer.URL)
	t.Cleanup(func() { _ = stream.Body.Close() })
	return reader
}

func nextHTTPServiceEvent(t *testing.T, reader *bufio.Reader) serviceEvent {
	t.Helper()
	frame := readEventFrame(t, reader)
	for strings.HasPrefix(frame, "event: project.opening\n") || strings.HasPrefix(frame, "event: project.upgrading\n") {
		frame = readEventFrame(t, reader)
	}
	nameLine, rest, ok := strings.Cut(frame, "\n")
	if !ok || !strings.HasPrefix(nameLine, "event: ") {
		t.Fatalf("invalid service event frame %q", frame)
	}
	dataLine, _, ok := strings.Cut(rest, "\n")
	if !ok || !strings.HasPrefix(dataLine, "data: ") {
		t.Fatalf("invalid service event frame %q", frame)
	}
	return serviceEvent{name: strings.TrimPrefix(nameLine, "event: "), data: []byte(strings.TrimPrefix(dataLine, "data: "))}
}

func startProxyDBWriter(t *testing.T, proxy *marasi.Proxy) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		proxy.WriteToDB()
		close(done)
	}()
	t.Cleanup(func() {
		close(proxy.DBWriteChannel)
		<-done
	})
}

func oneProxyLogPage(t *testing.T, server *Server) proxyLogList {
	t.Helper()
	response := requestControlAPI(server, http.MethodGet, "/logs", "")
	if response.Code != http.StatusOK {
		t.Fatalf("listing proxy logs: %d %s", response.Code, response.Body.String())
	}
	var page proxyLogList
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
		t.Fatalf("decoding proxy log page: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("wanted one proxy log, got %+v", page.Items)
	}
	return page
}

func assertProxyLogEventMatchesListItem(t *testing.T, eventData []byte, item proxyLogResponse) {
	t.Helper()
	listItem, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("encoding proxy log list item: %v", err)
	}
	if !bytes.Equal(eventData, listItem) {
		t.Fatalf("event payload %s did not match list item %s", eventData, listItem)
	}
}

func TestExtensionLogEvents(t *testing.T) {
	t.Parallel()

	t.Run("should announce each print line on /events as it is printed", func(t *testing.T) {
		server, proxy, reader := openExtensionEventServer(t)
		installed := installAndApproveTestPackage(t, server, map[string]string{
			"manifest.json": `{"id":"tfkr/printer","name":"printer","version":"1.0.0"}`,
			"index.json":    `{"hooks":[],"routes":{"emit":{}}}`,
			"routes.lua":    `return { emit = function() print("first", 1); print("second") return { ok = true } end }`,
		})
		runtime := findExtensionRuntime(proxy, installed.ID)
		if runtime == nil {
			t.Fatal("printer runtime missing")
		}
		// Drain extension.added and extension.updated from install + approve.
		for _, wantName := range []string{"extension.added", "extension.updated"} {
			if ev := nextHTTPServiceEvent(t, reader); ev.name != wantName {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantName, ev.name)
			}
		}

		if resp := requestControlAPI(server, http.MethodPost, "/extensions/"+installed.ID.String()+"/fn/emit", `{}`); resp.Code != http.StatusOK {
			t.Fatalf("calling emit: %d %s", resp.Code, resp.Body.String())
		}

		logs := runtime.LogSnapshot()
		if len(logs) != 2 {
			t.Fatalf("\nwanted:\n2 print lines\ngot:\n%+v", logs)
		}
		for _, entry := range logs {
			want := map[string]any{
				"id":         runtime.Data.ID.String(),
				"name":       "printer",
				"package_id": "tfkr/printer",
				"time":       entry.Time.Format(time.RFC3339Nano),
				"level":      string(extensions.ExtensionLogLevelInfo),
				"source":     string(extensions.ExtensionLogSourcePrint),
				"text":       entry.Text,
			}
			frame := readStreamFrame(t, reader)
			var got map[string]any
			if err := json.Unmarshal([]byte(frame.data), &got); err != nil {
				t.Fatalf("decoding %s: %v", frame.name, err)
			}
			if frame.id != "" || frame.name != "extension.log" || !reflect.DeepEqual(got, want) {
				t.Fatalf("\nwanted:\nlive extension.log (no id) %v\ngot:\nid=%q %s %v", want, frame.id, frame.name, got)
			}
		}
	})
}
