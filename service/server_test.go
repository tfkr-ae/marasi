package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

func newTestServer(proxy *marasi.Proxy, stop func()) *Server {
	return NewServer(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, nil, stop, "test-version", "test-instance", "test-project")
}

type statusListener struct {
	status ListenerStatus
}

func (l *statusListener) Status() ListenerStatus { return cloneListenerStatus(l.status) }
func (l *statusListener) Start(context.Context, ListenerSettings) (ListenerStatus, error) {
	panic("unexpected listener start")
}
func (l *statusListener) StartOn(context.Context, net.Listener) (ListenerStatus, error) {
	panic("unexpected listener start from a socket")
}
func (l *statusListener) Stop(context.Context) (ListenerStatus, error) {
	panic("unexpected listener stop")
}
func (l *statusListener) StopForHandover(context.Context) (*os.File, error) {
	panic("unexpected listener handover")
}
func (l *statusListener) Update(context.Context, ListenerSettings) (ListenerStatus, error) {
	panic("unexpected listener update")
}
func (l *statusListener) Shutdown() error { panic("unexpected listener shutdown") }
func (l *statusListener) controlEvents() (*eventBroadcaster, io.Writer) {
	return nil, nil
}

type stubTrafficRepository struct {
	domain.TrafficRepository
	row        *domain.RequestResponseRow
	items      []*domain.RequestResponseSummary
	nextCursor *uuid.UUID // ListNotes next cursor
	pageCursor *string    // ListTraffic next cursor
	notes      map[uuid.UUID]string

	// ListTraffic records its query and returns listErr when set.
	listed    bool
	listQuery domain.TrafficQuery
	listErr   error

	// indexIncomplete reports pairs still missing from the traffic index.
	indexIncomplete bool
}

type stubLaunchpadRepository struct {
	domain.LaunchpadRepository
	items     map[uuid.UUID]*domain.Launchpad
	order     []uuid.UUID
	listErr   error
	getErr    error
	updateErr error
	members   map[uuid.UUID][]*domain.RequestResponseSummary
	linkErr   error
	linked    []domain.LaunchpadRequest
}

func (s *stubLaunchpadRepository) GetLaunchpads() ([]*domain.Launchpad, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	items := make([]*domain.Launchpad, 0, len(s.order))
	for _, id := range s.order {
		item := *s.items[id]
		items = append(items, &item)
	}
	return items, nil
}

func (s *stubLaunchpadRepository) GetLaunchpad(id uuid.UUID) (*domain.Launchpad, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	item, ok := s.items[id]
	if !ok {
		return nil, domain.ErrLaunchpadNotFound
	}
	copy := *item
	return &copy, nil
}

func (s *stubLaunchpadRepository) CreateLaunchpad(name, description string) (uuid.UUID, error) {
	id := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")
	if s.items == nil {
		s.items = make(map[uuid.UUID]*domain.Launchpad)
	}
	s.items[id] = &domain.Launchpad{ID: id, Name: name, Description: description}
	s.order = append([]uuid.UUID{id}, s.order...)
	return id, nil
}

func (s *stubLaunchpadRepository) UpdateLaunchpad(id uuid.UUID, name, description *string) error {
	if s.updateErr != nil {
		return s.updateErr
	}
	item, ok := s.items[id]
	if !ok {
		return domain.ErrLaunchpadNotFound
	}
	if name != nil {
		item.Name = *name
	}
	if description != nil {
		item.Description = *description
	}
	return nil
}

func (s *stubLaunchpadRepository) GetLaunchpadRequests(id uuid.UUID, _ string, _ []string, _ string) ([]*domain.RequestResponseSummary, map[domain.JobName]bool, error) {
	complete := map[domain.JobName]bool{domain.JobTrafficIndex: true}
	items := s.members[id]
	if items == nil {
		return []*domain.RequestResponseSummary{}, complete, nil
	}
	return items, complete, nil
}

func (s *stubLaunchpadRepository) LinkRequestToLaunchpad(requestID, launchpadID uuid.UUID) error {
	if s.linkErr != nil {
		return s.linkErr
	}
	s.linked = append(s.linked, domain.LaunchpadRequest{LaunchpadID: launchpadID, RequestID: requestID})
	return nil
}

func (s *stubTrafficRepository) GetRequestResponseRow(id uuid.UUID) (*domain.RequestResponseRow, error) {
	if s.row != nil && s.row.Request.ID == id {
		return s.row, nil
	}
	return nil, errors.New("not found")
}

func (s *stubTrafficRepository) GetMetadata(id uuid.UUID) (map[string]any, error) {
	if s.row != nil && s.row.Request.ID == id {
		if s.row.Metadata == nil {
			return map[string]any{}, nil
		}
		return s.row.Metadata, nil
	}
	return nil, errors.New("not found")
}

func (s *stubTrafficRepository) UpdateMetadata(metadata map[string]any, ids ...uuid.UUID) error {
	for _, id := range ids {
		if s.row != nil && s.row.Request.ID == id {
			s.row.Metadata = metadata
		}
	}
	return nil
}

func (s *stubTrafficRepository) GetNote(id uuid.UUID) (string, error) {
	note, ok := s.notes[id]
	if !ok {
		return "", sql.ErrNoRows
	}
	return note, nil
}

func (s *stubTrafficRepository) UpdateNote(id uuid.UUID, note string) error {
	if s.notes == nil {
		s.notes = make(map[uuid.UUID]string)
	}
	s.notes[id] = note
	return nil
}

func (s *stubTrafficRepository) DeleteNote(id uuid.UUID) error {
	if _, ok := s.notes[id]; !ok {
		return errors.New("not found")
	}
	delete(s.notes, id)
	return nil
}

func (s *stubTrafficRepository) ListNotes(cursor *uuid.UUID, limit int) ([]*domain.RequestResponseSummary, *uuid.UUID, error) {
	items := s.items
	if items == nil {
		items = []*domain.RequestResponseSummary{}
	}
	matched := make([]*domain.RequestResponseSummary, 0, len(items))
	for _, item := range items {
		if cursor != nil && item.ID.String() >= cursor.String() {
			continue
		}
		note := item.Note
		if note == "" && s.notes != nil {
			note = s.notes[item.ID]
		}
		if note == "" {
			continue
		}
		copy := *item
		copy.Note = note
		matched = append(matched, &copy)
	}
	if limit < len(matched) {
		matched = matched[:limit]
		id := matched[len(matched)-1].ID
		return matched, &id, nil
	}
	return matched, s.nextCursor, nil
}

func (s *stubTrafficRepository) ListTrafficContext(_ context.Context, q domain.TrafficQuery) (domain.TrafficPage, error) {
	s.listed = true
	s.listQuery = q
	if s.listErr != nil {
		return domain.TrafficPage{}, s.listErr
	}
	items := s.items
	if items == nil {
		items = []*domain.RequestResponseSummary{}
	}
	if q.Limit < len(items) {
		items = items[:q.Limit]
	}
	return domain.TrafficPage{
		Items:      items,
		NextCursor: s.pageCursor,
		Complete:   map[domain.JobName]bool{domain.JobTrafficIndex: !s.indexIncomplete},
	}, nil
}

type shutdownOrderRecorder struct {
	*httptest.ResponseRecorder
	shutdownRequested func() bool
	respondedFirst    bool
}

func (r *shutdownOrderRecorder) WriteHeader(status int) {
	if !r.shutdownRequested() {
		r.respondedFirst = true
	}
	r.ResponseRecorder.WriteHeader(status)
}

func TestServiceStop(t *testing.T) {
	t.Parallel()

	t.Run("should request shutdown and return accepted", func(t *testing.T) {
		stopCalls := 0
		server := newTestServer(nil, func() { stopCalls++ })
		request := httptest.NewRequest(http.MethodPost, "/service/stop", nil)
		response := &shutdownOrderRecorder{
			ResponseRecorder:  httptest.NewRecorder(),
			shutdownRequested: func() bool { return stopCalls > 0 },
		}

		server.ServeHTTP(response, request)

		if stopCalls != 1 {
			t.Fatalf("\nwanted:\n1 stop call\ngot:\n%d", stopCalls)
		}
		if response.respondedFirst {
			t.Fatal("\nwanted:\nshutdown before response\ngot:\nresponse before shutdown")
		}
		if response.Code != http.StatusAccepted {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusAccepted, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		if got := response.Body.String(); got != "{\"status\":\"shutdown_in_progress\"}\n" {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", "{\"status\":\"shutdown_in_progress\"}\\n", got)
		}
	})

	t.Run("should request shutdown once across repeated requests", func(t *testing.T) {
		stopCalls := 0
		server := newTestServer(nil, func() { stopCalls++ })

		for range 2 {
			request := httptest.NewRequest(http.MethodPost, "/service/stop", nil)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)

			if response.Code != http.StatusAccepted {
				t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusAccepted, response.Code)
			}
			if got := response.Body.String(); got != "{\"status\":\"shutdown_in_progress\"}\n" {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", "{\"status\":\"shutdown_in_progress\"}\\n", got)
			}
		}

		if stopCalls != 1 {
			t.Fatalf("\nwanted:\n1 stop call\ngot:\n%d", stopCalls)
		}
	})

	t.Run("should reject other methods", func(t *testing.T) {
		server := newTestServer(nil, func() {})
		request := httptest.NewRequest(http.MethodGet, "/service/stop", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusMethodNotAllowed {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusMethodNotAllowed, response.Code)
		}
	})

	for _, path := range []string{"/service/unknown", "/stop"} {
		t.Run("should not find "+path, func(t *testing.T) {
			server := newTestServer(nil, func() {})
			request := httptest.NewRequest(http.MethodPost, path, nil)
			response := httptest.NewRecorder()

			server.ServeHTTP(response, request)

			if response.Code != http.StatusNotFound {
				t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusNotFound, response.Code)
			}
		})
	}
}

func TestServiceStatus(t *testing.T) {
	t.Parallel()

	t.Run("should report the supplied identity and active assigned listener", func(t *testing.T) {
		proxy, err := marasi.New()
		if err != nil {
			t.Fatalf("creating proxy: %v", err)
		}
		proxy.Addr = "wrong-address"
		proxy.Port = "1"
		listenerProxy := newListenerTestProxy()
		lifecycle := newListenerLifecycle(listenerProxy, nil)
		port := uint16(0)
		address := "127.0.0.1"
		status, err := lifecycle.Start(context.Background(), ListenerSettings{Address: &address, Port: &port})
		if err != nil {
			t.Fatalf("starting listener: %v", err)
		}
		t.Cleanup(func() {
			lifecycle.Shutdown()
		})

		server := NewServer(proxy, lifecycle, nil, func() {}, "13.09.2026", "work", "/work/juice-shop.marasi")
		request := httptest.NewRequest(http.MethodGet, "/service/status", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		want := fmt.Sprintf("{\"status\":\"running\",\"version\":\"13.09.2026\",\"api\":1,\"channel\":null,\"instance\":\"work\",\"project\":\"/work/juice-shop.marasi\",\"proxy_listener\":%q,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\""+runtime.GOOS+"\",\"run_id\":\""+server.RunID()+"\"}\n", *status.ProxyListener)
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}

		if _, err := lifecycle.Stop(context.Background()); err != nil {
			t.Fatalf("stopping listener: %v", err)
		}
		response = httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/service/status", nil))
		want = "{\"status\":\"running\",\"version\":\"13.09.2026\",\"api\":1,\"channel\":null,\"instance\":\"work\",\"project\":\"/work/juice-shop.marasi\",\"proxy_listener\":null,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\"" + runtime.GOOS + "\",\"run_id\":\"" + server.RunID() + "\"}\n"
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should report an inactive listener", func(t *testing.T) {
		proxy := &marasi.Proxy{}
		server := NewServer(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, nil, func() {}, "dev", "default", "/work/scratchpad.marasi")
		request := httptest.NewRequest(http.MethodGet, "/service/status", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		want := "{\"status\":\"running\",\"version\":\"dev\",\"api\":1,\"channel\":null,\"instance\":\"default\",\"project\":\"/work/scratchpad.marasi\",\"proxy_listener\":null,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\"" + runtime.GOOS + "\",\"run_id\":\"" + server.RunID() + "\"}\n"
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should return an internal error without an open project", func(t *testing.T) {
		proxy := &marasi.Proxy{}
		server := NewServer(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, nil, func() {}, "dev", "default", "")
		request := httptest.NewRequest(http.MethodGet, "/service/status", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusInternalServerError {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusInternalServerError, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		if got := response.Body.String(); got != "{\"error\":\"internal_server_error\"}\n" {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", "{\"error\":\"internal_server_error\"}\\n", got)
		}
	})

	t.Run("should reject other methods and leave unknown paths not found", func(t *testing.T) {
		proxy := &marasi.Proxy{}
		server := NewServer(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, nil, func() {}, "dev", "default", "scratchpad")
		for _, test := range []struct {
			method string
			path   string
			status int
		}{
			{method: http.MethodPost, path: "/service/status", status: http.StatusMethodNotAllowed},
			{method: http.MethodHead, path: "/service/status", status: http.StatusMethodNotAllowed},
			{method: http.MethodGet, path: "/service/unknown", status: http.StatusNotFound},
		} {
			request := httptest.NewRequest(test.method, test.path, nil)
			response := httptest.NewRecorder()

			server.ServeHTTP(response, request)

			if response.Code != test.status {
				t.Fatalf("\n%s %s wanted:\n%d\ngot:\n%d", test.method, test.path, test.status, response.Code)
			}
		}
	})
}

func TestListenerControl(t *testing.T) {
	t.Parallel()

	t.Run("should report listener status and enforce route methods", func(t *testing.T) {
		proxy := newListenerTestProxy()
		lifecycle := newListenerLifecycle(proxy, nil)
		t.Cleanup(func() { lifecycle.Shutdown() })
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "/work/scratchpad.marasi")

		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/listener/status", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		if got := response.Body.String(); got != "{\"status\":\"inactive\",\"proxy_listener\":null}\n" {
			t.Fatalf("\nwanted exact inactive status\ngot:\n%s", got)
		}

		for _, test := range []struct {
			method string
			path   string
			allow  string
		}{
			{method: http.MethodPost, path: "/listener/status", allow: http.MethodGet},
			{method: http.MethodGet, path: "/listener/start", allow: http.MethodPost},
			{method: http.MethodGet, path: "/listener/stop", allow: http.MethodPost},
			{method: http.MethodGet, path: "/listener/update", allow: http.MethodPost},
		} {
			response = httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(test.method, test.path, bytes.NewReader(nil)))
			if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != test.allow {
				t.Fatalf("\n%s %s wanted:\n405 Allow %s\ngot:\n%d Allow %s", test.method, test.path, test.allow, response.Code, response.Header().Get("Allow"))
			}
		}
	})

	t.Run("should start stop and update with exact status responses", func(t *testing.T) {
		proxy := newListenerTestProxy()
		lifecycle := newListenerLifecycle(proxy, nil)
		t.Cleanup(func() { lifecycle.Shutdown() })
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "/work/scratchpad.marasi")

		response := requestListener(t, server, http.MethodPost, "/listener/start", `{"address":"127.0.0.1","port":0}`)
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("\nwanted:\n200 application/json\ngot:\n%d %s", response.Code, response.Header().Get("Content-Type"))
		}
		var started ListenerStatus
		if err := json.Unmarshal(response.Body.Bytes(), &started); err != nil {
			t.Fatalf("decoding start response: %v", err)
		}
		startedAddress := statusAddress(t, started)
		wantStarted := fmt.Sprintf("{\"status\":\"active\",\"proxy_listener\":%q}\n", startedAddress)
		if got := response.Body.String(); got != wantStarted {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantStarted, got)
		}
		serviceStatus := httptest.NewRecorder()
		server.ServeHTTP(serviceStatus, httptest.NewRequest(http.MethodGet, "/service/status", nil))
		wantServiceStatus := fmt.Sprintf("{\"status\":\"running\",\"version\":\"dev\",\"api\":1,\"channel\":null,\"instance\":\"default\",\"project\":\"/work/scratchpad.marasi\",\"proxy_listener\":%q,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\""+runtime.GOOS+"\",\"run_id\":\""+server.RunID()+"\"}\n", startedAddress)
		if serviceStatus.Code != http.StatusOK || serviceStatus.Body.String() != wantServiceStatus {
			t.Fatalf("\nwanted synchronized service status:\n%s\ngot:\n%d %s", wantServiceStatus, serviceStatus.Code, serviceStatus.Body.String())
		}

		response = requestListener(t, server, http.MethodPost, "/listener/update", `{"address":"127.0.0.1","port":0}`)
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body.String())
		}
		var updated ListenerStatus
		if err := json.Unmarshal(response.Body.Bytes(), &updated); err != nil {
			t.Fatalf("decoding update response: %v", err)
		}
		if updated.Status != ListenerActive || statusAddress(t, updated) == startedAddress {
			t.Fatalf("\nwanted:\nactive replacement\ngot:\n%+v", updated)
		}

		response = requestListener(t, server, http.MethodPost, "/listener/stop", "")
		if response.Code != http.StatusOK || response.Body.String() != "{\"status\":\"inactive\",\"proxy_listener\":null}\n" {
			t.Fatalf("\nwanted:\n200 inactive status\ngot:\n%d %s", response.Code, response.Body.String())
		}
		serviceStatus = httptest.NewRecorder()
		server.ServeHTTP(serviceStatus, httptest.NewRequest(http.MethodGet, "/service/status", nil))
		wantServiceStatus = "{\"status\":\"running\",\"version\":\"dev\",\"api\":1,\"channel\":null,\"instance\":\"default\",\"project\":\"/work/scratchpad.marasi\",\"proxy_listener\":null,\"restart_required\":false,\"upstream_proxy\":\"\",\"upstream_proxy_configured\":true,\"control_listener\":null,\"os\":\"" + runtime.GOOS + "\",\"run_id\":\"" + server.RunID() + "\"}\n"
		if serviceStatus.Code != http.StatusOK || serviceStatus.Body.String() != wantServiceStatus {
			t.Fatalf("\nwanted synchronized inactive service status:\n%s\ngot:\n%d %s", wantServiceStatus, serviceStatus.Code, serviceStatus.Body.String())
		}
		response = requestListener(t, server, http.MethodPost, "/listener/start", "")
		assertListenerError(t, response, http.StatusBadRequest, "invalid_listener_request")
		response = requestListener(t, server, http.MethodPost, "/listener/start", "{}")
		assertListenerError(t, response, http.StatusBadRequest, "invalid_listener_request")
	})

	t.Run("should reject invalid mutation requests with the stable error", func(t *testing.T) {
		server := NewServer(nil, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, nil, func() {}, "dev", "default", "scratchpad")
		for _, test := range []struct {
			name string
			path string
			body string
		}{
			{name: "malformed JSON", path: "/listener/start", body: "{"},
			{name: "trailing JSON", path: "/listener/start", body: "{} {}"},
			{name: "null object", path: "/listener/start", body: "null"},
			{name: "empty start body", path: "/listener/start", body: ""},
			{name: "empty start object", path: "/listener/start", body: "{}"},
			{name: "start address only", path: "/listener/start", body: `{"address":"127.0.0.1"}`},
			{name: "start port only", path: "/listener/start", body: `{"port":0}`},
			{name: "unknown field", path: "/listener/start", body: `{"host":"127.0.0.1"}`},
			{name: "empty address", path: "/listener/start", body: `{"address":""}`},
			{name: "null address", path: "/listener/start", body: `{"address":null}`},
			{name: "negative port", path: "/listener/start", body: `{"port":-1}`},
			{name: "large port", path: "/listener/start", body: `{"port":65536}`},
			{name: "fractional port", path: "/listener/start", body: `{"port":1.5}`},
			{name: "null port", path: "/listener/start", body: `{"port":null}`},
			{name: "empty update body", path: "/listener/update", body: ""},
			{name: "empty update object", path: "/listener/update", body: "{}"},
			{name: "update address only", path: "/listener/update", body: `{"address":"127.0.0.1"}`},
			{name: "update port only", path: "/listener/update", body: `{"port":0}`},
			{name: "stop body", path: "/listener/stop", body: "{}"},
		} {
			t.Run(test.name, func(t *testing.T) {
				response := requestListener(t, server, http.MethodPost, test.path, test.body)
				if response.Code != http.StatusBadRequest || response.Header().Get("Content-Type") != "application/json" || response.Body.String() != "{\"error\":\"invalid_listener_request\"}\n" {
					t.Fatalf("\nwanted:\n400 application/json invalid_listener_request\ngot:\n%d %s %s", response.Code, response.Header().Get("Content-Type"), response.Body.String())
				}
			})
		}
	})

	t.Run("should report serving failure before readiness as unavailable and inactive", func(t *testing.T) {
		proxy := newListenerTestProxy()
		proxy.serve = func(net.Listener) error { return errors.New("serve failed before readiness") }
		lifecycle := newListenerLifecycle(proxy, nil)
		t.Cleanup(func() { lifecycle.Shutdown() })
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "/work/scratchpad.marasi")

		response := requestListener(t, server, http.MethodPost, "/listener/start", `{"address":"127.0.0.1","port":0}`)
		assertListenerError(t, response, http.StatusConflict, "listener_unavailable")
		response = requestListener(t, server, http.MethodGet, "/listener/status", "")
		if response.Code != http.StatusOK || response.Body.String() != "{\"status\":\"inactive\",\"proxy_listener\":null}\n" {
			t.Fatalf("\nwanted:\ninactive listener status\ngot:\n%d %s", response.Code, response.Body.String())
		}
		serviceStatus := httptest.NewRecorder()
		server.ServeHTTP(serviceStatus, httptest.NewRequest(http.MethodGet, "/service/status", nil))
		if serviceStatus.Code != http.StatusOK || !strings.Contains(serviceStatus.Body.String(), `"proxy_listener":null`) {
			t.Fatalf("\nwanted:\nservice status with inactive listener\ngot:\n%d %s", serviceStatus.Code, serviceStatus.Body.String())
		}
	})

	t.Run("should map state and bind failures while logging WebSocket close errors", func(t *testing.T) {
		proxy := newListenerTestProxy()
		var log bytes.Buffer
		lifecycle := newListenerLifecycle(proxy, &log)
		t.Cleanup(func() { lifecycle.Shutdown() })
		server := NewServer(nil, lifecycle, nil, func() {}, "dev", "default", "scratchpad")

		response := requestListener(t, server, http.MethodPost, "/listener/update", `{"address":"127.0.0.1","port":0}`)
		assertListenerError(t, response, http.StatusConflict, "listener_inactive")
		occupiedStart, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("occupying listener start endpoint: %v", err)
		}
		defer occupiedStart.Close()
		response = requestListener(t, server, http.MethodPost, "/listener/start", fmt.Sprintf(`{"address":"127.0.0.1","port":%d}`, occupiedStart.Addr().(*net.TCPAddr).Port))
		assertListenerError(t, response, http.StatusConflict, "listener_unavailable")
		response = requestListener(t, server, http.MethodPost, "/listener/start", `{"address":"127.0.0.1","port":0}`)
		if response.Code != http.StatusOK {
			t.Fatalf("starting listener: %d %s", response.Code, response.Body.String())
		}
		response = requestListener(t, server, http.MethodPost, "/listener/start", `{"address":"127.0.0.1","port":0}`)
		assertListenerError(t, response, http.StatusConflict, "listener_already_active")

		occupied, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("occupying listener endpoint: %v", err)
		}
		defer occupied.Close()
		port := occupied.Addr().(*net.TCPAddr).Port
		response = requestListener(t, server, http.MethodPost, "/listener/update", fmt.Sprintf(`{"address":"127.0.0.1","port":%d}`, port))
		assertListenerError(t, response, http.StatusConflict, "listener_unavailable")
		if log.Len() == 0 || bytes.Contains(response.Body.Bytes(), log.Bytes()) {
			t.Fatalf("\nwanted:\nbind details only in instance log\ngot response:\n%s\ngot log:\n%s", response.Body.String(), log.String())
		}

		proxy.cleanupErr = errors.New("secret cleanup detail")
		response = requestListener(t, server, http.MethodPost, "/listener/stop", "")
		if response.Code != http.StatusOK || response.Body.String() != "{\"status\":\"inactive\",\"proxy_listener\":null}\n" {
			t.Fatalf("\nwanted:\n200 inactive listener\ngot:\n%d %s", response.Code, response.Body.String())
		}
		if !strings.Contains(log.String(), "secret cleanup detail") || strings.Contains(response.Body.String(), "secret cleanup detail") {
			t.Fatalf("\nwanted:\ncleanup details only in instance log\ngot response:\n%s\ngot log:\n%s", response.Body.String(), log.String())
		}
		response = requestListener(t, server, http.MethodPost, "/listener/stop", "")
		if response.Code != http.StatusOK || response.Body.String() != "{\"status\":\"inactive\",\"proxy_listener\":null}\n" {
			t.Fatalf("\nwanted:\nidempotent inactive stop\ngot:\n%d %s", response.Code, response.Body.String())
		}
	})
}

func requestListener(t *testing.T, server *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func assertListenerError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	want := fmt.Sprintf("{\"error\":%q}\n", code)
	if response.Code != status || response.Header().Get("Content-Type") != "application/json" || response.Body.String() != want {
		t.Fatalf("\nwanted:\n%d application/json %s\ngot:\n%d %s %s", status, want, response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}
}

func TestLaunchpadControlAPI(t *testing.T) {
	t.Parallel()

	id := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")

	t.Run("should create an empty launchpad and publish the mutation", func(t *testing.T) {
		repo := &stubLaunchpadRepository{}
		server := newTestServer(&marasi.Proxy{LaunchpadRepo: repo}, func() {})
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		response := requestLaunchpad(server, http.MethodPost, "/launchpad", `{"name":"Login","description":"Try variants"}`)

		want := `{"id":"01938032-1b17-7243-b035-e6a9f4645904","name":"Login","description":"Try variants"}` + "\n"
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
		event := <-subscriber.events
		if event.name != "launchpad.created" || string(event.data) != strings.TrimSpace(want) {
			t.Fatalf("\nwanted:\nlaunchpad.created %s\ngot:\n%s %s", strings.TrimSpace(want), event.name, event.data)
		}
	})

	t.Run("should reject invalid create bodies", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{LaunchpadRepo: &stubLaunchpadRepository{}}, func() {})
		for _, body := range []string{`{}`, `{"name":""}`, `{"name":"x","extra":true}`, `{"name":"x"} {}`} {
			response := requestLaunchpad(server, http.MethodPost, "/launchpad", body)
			if response.Code != http.StatusBadRequest || response.Body.String() != "{\"error\":\"invalid_launchpad_request\"}\n" {
				t.Fatalf("\nbody %s wanted:\n400 invalid_launchpad_request\ngot:\n%d %s", body, response.Code, response.Body.String())
			}
		}
	})

	t.Run("should list launchpads and keep an empty list stable", func(t *testing.T) {
		older := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		repo := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{
			id:    {ID: id, Name: "New", Description: "newest"},
			older: {ID: older, Name: "Old", Description: "oldest"},
		}, order: []uuid.UUID{id, older}}
		server := newTestServer(&marasi.Proxy{LaunchpadRepo: repo}, func() {})
		response := requestLaunchpad(server, http.MethodGet, "/launchpad", "")
		want := `{"items":[{"id":"01938032-1b17-7243-b035-e6a9f4645904","name":"New","description":"newest","entry_count":0,"last_status_code":null},{"id":"0193802f-f0e7-73d9-a764-06d21e367809","name":"Old","description":"oldest","entry_count":0,"last_status_code":null}]}` + "\n"
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}

		empty := newTestServer(&marasi.Proxy{LaunchpadRepo: &stubLaunchpadRepository{}}, func() {})
		response = requestLaunchpad(empty, http.MethodGet, "/launchpad", "")
		if response.Code != http.StatusOK || response.Body.String() != "{\"items\":[]}\n" {
			t.Fatalf("\nwanted:\n200 {\"items\":[]}\ngot:\n%d %s", response.Code, response.Body.String())
		}
	})

	t.Run("should get an empty launchpad and reject bad or missing ids", func(t *testing.T) {
		repo := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{id: {ID: id, Name: "Login", Description: ""}}}
		server := newTestServer(&marasi.Proxy{LaunchpadRepo: repo}, func() {})
		response := requestLaunchpad(server, http.MethodGet, "/launchpad/"+id.String(), "")
		want := `{"id":"01938032-1b17-7243-b035-e6a9f4645904","name":"Login","description":"","items":[],"index":{"complete":true}}` + "\n"
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
		assertLaunchpadError(t, requestLaunchpad(server, http.MethodGet, "/launchpad/not-a-uuid", ""), http.StatusBadRequest, "bad_request")
		assertLaunchpadError(t, requestLaunchpad(server, http.MethodGet, "/launchpad/0193802f-f0e7-73d9-a764-06d21e367809", ""), http.StatusNotFound, "not_found")
	})

	t.Run("should link a traffic pair and publish the mutation", func(t *testing.T) {
		requestID := uuid.MustParse("01938033-298e-73dc-b640-eb321b621154")
		repo := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{id: {ID: id, Name: "Login"}}}
		traffic := &stubTrafficRepository{row: &domain.RequestResponseRow{Request: domain.ProxyRequest{ID: requestID}}}
		server := newTestServer(&marasi.Proxy{LaunchpadRepo: repo, TrafficRepo: traffic}, func() {})
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestLaunchpad(server, http.MethodPost, "/launchpad/"+id.String()+"/link", `{"request_id":"`+requestID.String()+`"}`)
		want := `{"launchpad_id":"` + id.String() + `","request_id":"` + requestID.String() + `"}` + "\n"
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
		if len(repo.linked) != 1 || repo.linked[0].LaunchpadID != id || repo.linked[0].RequestID != requestID {
			t.Fatalf("\nwanted:\none link for %s and %s\ngot:\n%v", id, requestID, repo.linked)
		}
		event := <-subscriber.events
		if event.name != "launchpad.linked" || string(event.data) != strings.TrimSpace(want) {
			t.Fatalf("\nwanted:\nlaunchpad.linked %s\ngot:\n%s %s", strings.TrimSpace(want), event.name, event.data)
		}
	})

	t.Run("should return traffic summaries oldest-first with missing-response values", func(t *testing.T) {
		older := uuid.MustParse("01938030-1b17-7243-b035-e6a9f4645904")
		newer := uuid.MustParse("01938031-1b17-7243-b035-e6a9f4645904")
		requestedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		respondedAt := requestedAt.Add(time.Second)
		repo := &stubLaunchpadRepository{
			items: map[uuid.UUID]*domain.Launchpad{id: {ID: id, Name: "Login", Description: "Try variants"}},
			members: map[uuid.UUID][]*domain.RequestResponseSummary{id: {
				{ID: older, Scheme: "https", Method: "GET", Host: "example.com", Path: "/seed", Status: "N/A", StatusCode: -1, Length: "0", Metadata: map[string]any{"source": "seed", "prettified-request": "omit"}, RequestedAt: requestedAt},
				{ID: newer, Scheme: "https", Method: "POST", Host: "example.com", Path: "/login", Status: "200 OK", StatusCode: 200, ContentType: "text/plain", Length: "2", Metadata: map[string]any{}, RequestedAt: requestedAt, RespondedAt: respondedAt},
			}},
		}
		server := newTestServer(&marasi.Proxy{LaunchpadRepo: repo}, func() {})
		response := requestLaunchpad(server, http.MethodGet, "/launchpad/"+id.String(), "")
		want := `{"id":"` + id.String() + `","name":"Login","description":"Try variants","items":[{"id":"` + older.String() + `","number":0,"scheme":"https","method":"GET","host":"example.com","path":"/seed","status":"N/A","status_code":-1,"content_type":"","length":"0","metadata":{"source":"seed"},"requested_at":"2026-01-02T03:04:05Z","responded_at":null,"highlight":null,"upstream_proxy":null,"client_protocol":"","origin_protocol":"","streamed":null,"index_cut":{"request_body":false,"response_body":false}},{"id":"` + newer.String() + `","number":0,"scheme":"https","method":"POST","host":"example.com","path":"/login","status":"200 OK","status_code":200,"content_type":"text/plain","length":"2","metadata":{},"requested_at":"2026-01-02T03:04:05Z","responded_at":"2026-01-02T03:04:06Z","highlight":null,"upstream_proxy":null,"client_protocol":"","origin_protocol":"","streamed":null,"index_cut":{"request_body":false,"response_body":false}}],"index":{"complete":true}}` + "\n"
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
	})

	t.Run("should reject invalid duplicate and missing links", func(t *testing.T) {
		requestID := uuid.MustParse("01938033-298e-73dc-b640-eb321b621154")
		pair := &stubTrafficRepository{row: &domain.RequestResponseRow{Request: domain.ProxyRequest{ID: requestID}}}
		for _, body := range []string{`{}`, `{"request_id":"bad"}`, `{"request_id":"` + requestID.String() + `","extra":true}`, `{"request_id":"` + requestID.String() + `"} {}`} {
			repo := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{id: {ID: id}}}
			server := newTestServer(&marasi.Proxy{LaunchpadRepo: repo, TrafficRepo: pair}, func() {})
			assertLaunchpadError(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+id.String()+"/link", body), http.StatusBadRequest, "invalid_launchpad_request")
		}

		duplicate := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{id: {ID: id}}, linkErr: domain.ErrLaunchpadAlreadyLinked}
		server := newTestServer(&marasi.Proxy{LaunchpadRepo: duplicate, TrafficRepo: pair}, func() {})
		assertLaunchpadError(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+id.String()+"/link", `{"request_id":"`+requestID.String()+`"}`), http.StatusConflict, "already_linked")

		missingPad := newTestServer(&marasi.Proxy{LaunchpadRepo: &stubLaunchpadRepository{}, TrafficRepo: pair}, func() {})
		assertLaunchpadError(t, requestLaunchpad(missingPad, http.MethodPost, "/launchpad/0193802f-f0e7-73d9-a764-06d21e367809/link", `{"request_id":"`+requestID.String()+`"}`), http.StatusNotFound, "not_found")

		missingPair := newTestServer(&marasi.Proxy{LaunchpadRepo: &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{id: {ID: id}}}, TrafficRepo: &stubTrafficRepository{}}, func() {})
		assertLaunchpadError(t, requestLaunchpad(missingPair, http.MethodPost, "/launchpad/"+id.String()+"/link", `{"request_id":"`+requestID.String()+`"}`), http.StatusNotFound, "not_found")
	})

	t.Run("should launch a working copy and return its launch id", func(t *testing.T) {
		received := make(chan *http.Request, 1)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received <- r
			w.WriteHeader(http.StatusNoContent)
		}))
		defer origin.Close()
		host := strings.TrimPrefix(origin.URL, "http://")
		raw := "POST /login HTTP/1.1\r\nHost: " + host + "\r\nContent-Length: 4\r\n\r\nbody"
		repo := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{id: {ID: id, Name: "Login"}}}
		proxy := newListeningProxy(t)
		proxy.LaunchpadRepo = repo
		server := newTestServer(proxy, func() {})

		body := `{"raw":"` + base64.StdEncoding.EncodeToString([]byte(raw)) + `","scheme":"http"}`
		response := requestLaunchpad(server, http.MethodPost, "/launchpad/"+id.String()+"/launch", body)
		var started struct {
			LaunchID string `json:"launch_id"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &started); err != nil || response.Code != http.StatusOK || response.Body.String() != `{"launch_id":"`+started.LaunchID+`","status":"pending"}`+"\n" {
			t.Fatalf("\nwanted:\n200 pending launch\ngot:\n%d %s", response.Code, response.Body.String())
		}
		request := <-received
		if request.Method != http.MethodPost || request.URL.Path != "/login" || request.Header.Get("x-marasi-launch-id") != "" {
			t.Fatalf("\nwanted:\nPOST /login with no launch id field\ngot:\n%s %s with launch %s", request.Method, request.URL.Path, request.Header.Get("x-marasi-launch-id"))
		}
	})

	t.Run("should reject invalid launches before sending", func(t *testing.T) {
		repo := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{id: {ID: id}}}
		server := newTestServer(&marasi.Proxy{LaunchpadRepo: repo}, func() {})
		invalidRaw := base64.StdEncoding.EncodeToString([]byte("not an HTTP request"))
		missingHost := base64.StdEncoding.EncodeToString([]byte("GET / HTTP/1.1\r\n\r\n"))
		for _, body := range []string{
			`{"raw":"%%%","scheme":"http"}`,
			`{"raw":"` + invalidRaw + `","scheme":"http"}`,
			`{"raw":"` + missingHost + `","scheme":"http"}`,
			`{"raw":"` + invalidRaw + `","scheme":"ftp"}`,
			`{"raw":"` + invalidRaw + `","scheme":"http","extra":true}`,
		} {
			assertLaunchpadError(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+id.String()+"/launch", body), http.StatusBadRequest, "invalid_launchpad_request")
		}

		missing := newTestServer(&marasi.Proxy{LaunchpadRepo: &stubLaunchpadRepository{}}, func() {})
		validRaw := base64.StdEncoding.EncodeToString([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
		assertLaunchpadError(t, requestLaunchpad(missing, http.MethodPost, "/launchpad/"+id.String()+"/launch", `{"raw":"`+validRaw+`","scheme":"http"}`), http.StatusNotFound, "not_found")
	})

	t.Run("should update only supplied fields and publish the result", func(t *testing.T) {
		repo := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{id: {ID: id, Name: "Login", Description: "old"}}}
		server := newTestServer(&marasi.Proxy{LaunchpadRepo: repo}, func() {})
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)
		response := requestLaunchpad(server, http.MethodPost, "/launchpad/"+id.String(), `{"description":""}`)
		want := `{"id":"01938032-1b17-7243-b035-e6a9f4645904","name":"Login","description":""}` + "\n"
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body.String())
		}
		event := <-subscriber.events
		if event.name != "launchpad.updated" || string(event.data) != strings.TrimSpace(want) {
			t.Fatalf("\nwanted:\nlaunchpad.updated %s\ngot:\n%s %s", strings.TrimSpace(want), event.name, event.data)
		}

		assertLaunchpadError(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+id.String(), `{"name":""}`), http.StatusBadRequest, "invalid_launchpad_request")
		assertLaunchpadError(t, requestLaunchpad(server, http.MethodPost, "/launchpad/not-a-uuid", `{}`), http.StatusBadRequest, "bad_request")
		assertLaunchpadError(t, requestLaunchpad(server, http.MethodPost, "/launchpad/0193802f-f0e7-73d9-a764-06d21e367809", `{}`), http.StatusNotFound, "not_found")
	})

	t.Run("should not report repository failures as missing launchpads", func(t *testing.T) {
		failure := errors.New("database unavailable")
		for _, test := range []struct {
			method string
			path   string
			body   string
			repo   *stubLaunchpadRepository
		}{
			{method: http.MethodGet, path: "/launchpad", repo: &stubLaunchpadRepository{listErr: failure}},
			{method: http.MethodGet, path: "/launchpad/" + id.String(), repo: &stubLaunchpadRepository{getErr: failure}},
			{method: http.MethodPost, path: "/launchpad/" + id.String(), body: `{}`, repo: &stubLaunchpadRepository{updateErr: failure}},
		} {
			server := newTestServer(&marasi.Proxy{LaunchpadRepo: test.repo}, func() {})
			assertLaunchpadError(t, requestLaunchpad(server, test.method, test.path, test.body), http.StatusInternalServerError, "internal_server_error")
		}
	})
}

func requestLaunchpad(server *Server, method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func assertLaunchpadError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	want := fmt.Sprintf("{\"error\":%q}\n", code)
	if response.Code != status || response.Body.String() != want {
		t.Fatalf("\nwanted:\n%d %s\ngot:\n%d %s", status, want, response.Code, response.Body.String())
	}
}

func TestTrafficGet(t *testing.T) {
	t.Parallel()

	t.Run("should return a stored pair as nested json", func(t *testing.T) {
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		repo := &stubTrafficRepository{
			row: &domain.RequestResponseRow{
				Request: domain.ProxyRequest{
					ID:          id,
					Scheme:      "https",
					Method:      "GET",
					Host:        "example.com",
					Path:        "/a",
					Raw:         []byte{0xff, 0x00, 0x01},
					RequestedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				},
				Response: domain.ProxyResponse{
					ID:          id,
					Status:      "200 OK",
					StatusCode:  200,
					ContentType: "application/json",
					Length:      "12",
					Raw:         []byte{0x80, 0x81, 0x82},
					RespondedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
				},
				Metadata: map[string]any{"foo": "bar"},
				Note:     "a note",
			},
		}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic/"+id.String(), nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		want := "{\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"number\":0,\"note\":\"a note\",\"metadata\":{\"foo\":\"bar\"},\"highlight\":null,\"request\":{\"scheme\":\"https\",\"method\":\"GET\",\"host\":\"example.com\",\"path\":\"/a\",\"raw\":\"/wAB\",\"requested_at\":\"2026-01-02T03:04:05Z\"},\"response\":{\"status\":\"200 OK\",\"status_code\":200,\"content_type\":\"application/json\",\"length\":\"12\",\"raw\":\"gIGC\",\"responded_at\":\"2026-01-02T03:04:06Z\"},\"prettified\":{\"request\":null,\"response\":null},\"upstream_proxy\":null,\"client_protocol\":\"\",\"origin_protocol\":\"\",\"streamed\":null,\"index_cut\":{\"request_body\":false,\"response_body\":false}}\n"
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should return prettified copies outside metadata", func(t *testing.T) {
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		repo := &stubTrafficRepository{
			row: &domain.RequestResponseRow{
				Request: domain.ProxyRequest{
					ID:          id,
					Scheme:      "https",
					Method:      "GET",
					Host:        "example.com",
					Path:        "/a",
					Raw:         []byte{0xff, 0x00, 0x01},
					RequestedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				},
				Response: domain.ProxyResponse{
					ID:          id,
					Status:      "200 OK",
					StatusCode:  200,
					ContentType: "application/json",
					Length:      "12",
					Raw:         []byte{0x80, 0x81, 0x82},
					RespondedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
				},
				Metadata: map[string]any{
					"foo":                 "bar",
					"prettified-request":  "pretty-req",
					"prettified-response": "pretty-res",
				},
				Note:       "a note",
				Prettified: domain.Prettified{Request: "pretty-req"},
			},
		}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic/"+id.String(), nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		want := "{\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"number\":0,\"note\":\"a note\",\"metadata\":{\"foo\":\"bar\"},\"highlight\":null,\"request\":{\"scheme\":\"https\",\"method\":\"GET\",\"host\":\"example.com\",\"path\":\"/a\",\"raw\":\"/wAB\",\"requested_at\":\"2026-01-02T03:04:05Z\"},\"response\":{\"status\":\"200 OK\",\"status_code\":200,\"content_type\":\"application/json\",\"length\":\"12\",\"raw\":\"gIGC\",\"responded_at\":\"2026-01-02T03:04:06Z\"},\"prettified\":{\"request\":\"pretty-req\",\"response\":null},\"upstream_proxy\":null,\"client_protocol\":\"\",\"origin_protocol\":\"\",\"streamed\":null,\"index_cut\":{\"request_body\":false,\"response_body\":false}}\n"
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should report responded_at as null for a pair with no response", func(t *testing.T) {
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		repo := &stubTrafficRepository{
			row: &domain.RequestResponseRow{
				Request: domain.ProxyRequest{
					ID:          id,
					Scheme:      "https",
					Method:      "GET",
					Host:        "example.com",
					Path:        "/a",
					Raw:         []byte("GET /a"),
					RequestedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				},
				Response: domain.ProxyResponse{ID: id, Status: "N/A", StatusCode: -1, Length: "0"},
				Metadata: map[string]any{},
			},
		}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic/"+id.String(), nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		want := "{\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"number\":0,\"note\":\"\",\"metadata\":{},\"highlight\":null,\"request\":{\"scheme\":\"https\",\"method\":\"GET\",\"host\":\"example.com\",\"path\":\"/a\",\"raw\":\"R0VUIC9h\",\"requested_at\":\"2026-01-02T03:04:05Z\"},\"response\":{\"status\":\"N/A\",\"status_code\":-1,\"content_type\":\"\",\"length\":\"0\",\"raw\":null,\"responded_at\":null},\"prettified\":{\"request\":null,\"response\":null},\"upstream_proxy\":null,\"client_protocol\":\"\",\"origin_protocol\":\"\",\"streamed\":null,\"index_cut\":{\"request_body\":false,\"response_body\":false}}\n"
		if got := response.Body.String(); response.Code != http.StatusOK || got != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, got)
		}
	})

	t.Run("should not find a well-formed unknown id", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{TrafficRepo: &stubTrafficRepository{}}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic/01938032-1b17-7243-b035-e6a9f4645904", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusNotFound {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusNotFound, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		if got := response.Body.String(); got != "{\"error\":\"not_found\"}\n" {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", "{\"error\":\"not_found\"}\\n", got)
		}
	})

	t.Run("should reject an unparseable id", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{TrafficRepo: &stubTrafficRepository{}}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic/not-a-uuid", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusBadRequest, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		if got := response.Body.String(); got != "{\"error\":\"bad_request\"}\n" {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", "{\"error\":\"bad_request\"}\\n", got)
		}
	})

	t.Run("should reject other methods", func(t *testing.T) {
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		server := newTestServer(&marasi.Proxy{TrafficRepo: &stubTrafficRepository{}}, func() {})
		request := httptest.NewRequest(http.MethodPost, "/traffic/"+id.String(), nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusMethodNotAllowed {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusMethodNotAllowed, response.Code)
		}
	})
}

func TestTrafficList(t *testing.T) {
	t.Parallel()

	t.Run("should return a page of summaries", func(t *testing.T) {
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		repo := &stubTrafficRepository{
			items: []*domain.RequestResponseSummary{{
				ID:          id,
				Scheme:      "https",
				Method:      "GET",
				Host:        "example.com",
				Path:        "/a",
				Status:      "200 OK",
				StatusCode:  200,
				ContentType: "application/json",
				Length:      "12",
				Metadata:    map[string]any{"foo": "bar"},
				RequestedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				RespondedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
			}},
		}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		want := "{\"items\":[{\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"number\":0,\"scheme\":\"https\",\"method\":\"GET\",\"host\":\"example.com\",\"path\":\"/a\",\"status\":\"200 OK\",\"status_code\":200,\"content_type\":\"application/json\",\"length\":\"12\",\"metadata\":{\"foo\":\"bar\"},\"requested_at\":\"2026-01-02T03:04:05Z\",\"responded_at\":\"2026-01-02T03:04:06Z\",\"highlight\":null,\"upstream_proxy\":null,\"client_protocol\":\"\",\"origin_protocol\":\"\",\"streamed\":null,\"index_cut\":{\"request_body\":false,\"response_body\":false}}],\"next_cursor\":null,\"prev_cursor\":null,\"as_of\":null,\"index\":{\"complete\":true}}\n"
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should omit prettified metadata keys and raw bytes", func(t *testing.T) {
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		repo := &stubTrafficRepository{
			items: []*domain.RequestResponseSummary{{
				ID:          id,
				Scheme:      "https",
				Method:      "GET",
				Host:        "example.com",
				Path:        "/a",
				Status:      "200 OK",
				StatusCode:  200,
				ContentType: "application/json",
				Length:      "12",
				Metadata: map[string]any{
					"foo":                 "bar",
					"prettified-request":  "pretty-req",
					"prettified-response": "pretty-res",
				},
				RequestedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				RespondedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
			}},
		}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		want := "{\"items\":[{\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"number\":0,\"scheme\":\"https\",\"method\":\"GET\",\"host\":\"example.com\",\"path\":\"/a\",\"status\":\"200 OK\",\"status_code\":200,\"content_type\":\"application/json\",\"length\":\"12\",\"metadata\":{\"foo\":\"bar\"},\"requested_at\":\"2026-01-02T03:04:05Z\",\"responded_at\":\"2026-01-02T03:04:06Z\",\"highlight\":null,\"upstream_proxy\":null,\"client_protocol\":\"\",\"origin_protocol\":\"\",\"streamed\":null,\"index_cut\":{\"request_body\":false,\"response_body\":false}}],\"next_cursor\":null,\"prev_cursor\":null,\"as_of\":null,\"index\":{\"complete\":true}}\n"
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should include in-flight rows with status code -1 and null responded_at", func(t *testing.T) {
		id := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		repo := &stubTrafficRepository{
			items: []*domain.RequestResponseSummary{{
				ID:          id,
				Scheme:      "https",
				Method:      "GET",
				Host:        "example.com",
				Path:        "/a",
				Status:      "N/A",
				StatusCode:  -1,
				Length:      "0",
				Metadata:    map[string]any{},
				RequestedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			}},
		}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		want := "{\"items\":[{\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"number\":0,\"scheme\":\"https\",\"method\":\"GET\",\"host\":\"example.com\",\"path\":\"/a\",\"status\":\"N/A\",\"status_code\":-1,\"content_type\":\"\",\"length\":\"0\",\"metadata\":{},\"requested_at\":\"2026-01-02T03:04:05Z\",\"responded_at\":null,\"highlight\":null,\"upstream_proxy\":null,\"client_protocol\":\"\",\"origin_protocol\":\"\",\"streamed\":null,\"index_cut\":{\"request_body\":false,\"response_body\":false}}],\"next_cursor\":null,\"prev_cursor\":null,\"as_of\":null,\"index\":{\"complete\":true}}\n"
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should return the page oldest first with next_cursor when another page exists", func(t *testing.T) {
		newer := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")
		older := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		olderToken := "older-token"
		repo := &stubTrafficRepository{
			items: []*domain.RequestResponseSummary{
				{ID: newer, Length: "0", RequestedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)},
				{ID: older, Length: "0", RequestedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
			},
			pageCursor: &olderToken,
		}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic?limit=2", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		want := "{\"items\":[{\"id\":\"0193802f-f0e7-73d9-a764-06d21e367809\",\"number\":0,\"scheme\":\"\",\"method\":\"\",\"host\":\"\",\"path\":\"\",\"status\":\"\",\"status_code\":0,\"content_type\":\"\",\"length\":\"0\",\"metadata\":{},\"requested_at\":\"2026-01-02T03:04:05Z\",\"responded_at\":null,\"highlight\":null,\"upstream_proxy\":null,\"client_protocol\":\"\",\"origin_protocol\":\"\",\"streamed\":null,\"index_cut\":{\"request_body\":false,\"response_body\":false}},{\"id\":\"01938032-1b17-7243-b035-e6a9f4645904\",\"number\":0,\"scheme\":\"\",\"method\":\"\",\"host\":\"\",\"path\":\"\",\"status\":\"\",\"status_code\":0,\"content_type\":\"\",\"length\":\"0\",\"metadata\":{},\"requested_at\":\"2026-01-02T03:04:06Z\",\"responded_at\":null,\"highlight\":null,\"upstream_proxy\":null,\"client_protocol\":\"\",\"origin_protocol\":\"\",\"streamed\":null,\"index_cut\":{\"request_body\":false,\"response_body\":false}}],\"next_cursor\":\"older-token\",\"prev_cursor\":null,\"as_of\":null,\"index\":{\"complete\":true}}\n"
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should default limit to 200", func(t *testing.T) {
		repo := &stubTrafficRepository{}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		response := httptest.NewRecorder()

		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/traffic", nil))

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if repo.listQuery.Limit != 200 {
			t.Fatalf("\nwanted:\n200\ngot:\n%d", repo.listQuery.Limit)
		}
	})

	t.Run("should reject a limit below 1, above 500, or a non-integer", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{TrafficRepo: &stubTrafficRepository{}}, func() {})
		for _, raw := range []string{"0", "501", "abc", "1.5"} {
			request := httptest.NewRequest(http.MethodGet, "/traffic?limit="+raw, nil)
			response := httptest.NewRecorder()

			server.ServeHTTP(response, request)

			if response.Code != http.StatusBadRequest {
				t.Fatalf("\nlimit %s wanted:\n%d\ngot:\n%d", raw, http.StatusBadRequest, response.Code)
			}
			if got := response.Header().Get("Content-Type"); got != "application/json" {
				t.Fatalf("\nlimit %s wanted:\napplication/json\ngot:\n%s", raw, got)
			}
			if got := response.Body.String(); got != "{\"error\":\"bad_request\"}\n" {
				t.Fatalf("\nlimit %s wanted:\n%s\ngot:\n%s", raw, "{\"error\":\"bad_request\"}\\n", got)
			}
		}
	})

	t.Run("should return 400 invalid_cursor for a cursor the repository rejects", func(t *testing.T) {
		repo := &stubTrafficRepository{listErr: fmt.Errorf("%w: not a cursor token", domain.ErrInvalidCursor)}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic?cursor=not-a-cursor", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusBadRequest, response.Code)
		}
		if got, want := response.Body.String(), "{\"error\":\"invalid_cursor\",\"message\":\"invalid cursor: not a cursor token\"}\n"; got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should reject a malformed as_of or direction", func(t *testing.T) {
		for _, query := range []string{"as_of=nope", "direction=sideways", "direction=forward&direction=backward"} {
			repo := &stubTrafficRepository{}
			server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
			response := httptest.NewRecorder()

			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/traffic?"+query, nil))

			if response.Code != http.StatusBadRequest {
				t.Fatalf("\n%s wanted:\n%d\ngot:\n%d", query, http.StatusBadRequest, response.Code)
			}
			if got := response.Body.String(); got != "{\"error\":\"bad_request\"}\n" {
				t.Fatalf("\n%s wanted:\nbad_request\ngot:\n%s", query, got)
			}
			if repo.listed {
				t.Fatalf("\n%s wanted:\nno repository call", query)
			}
		}
	})

	t.Run("should reject other methods", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{TrafficRepo: &stubTrafficRepository{}}, func() {})
		request := httptest.NewRequest(http.MethodPost, "/traffic", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusMethodNotAllowed {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusMethodNotAllowed, response.Code)
		}
	})

	t.Run("should pass q, exclude, cursor, direction, as_of and limit to the repository", func(t *testing.T) {
		asOf := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")
		repo := &stubTrafficRepository{}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic?q="+url.QueryEscape(`host = "*.example.com" AND status_code >= 500`)+
			"&exclude=image/*&exclude="+url.QueryEscape("text/html; charset=utf-8")+
			"&limit=1&cursor=opaque-token&direction=backward&as_of="+asOf.String(), nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		want := domain.TrafficQuery{
			Text:      `host = "*.example.com" AND status_code >= 500`,
			Exclusion: []string{"image/*", "text/html; charset=utf-8"},
			Cursor:    "opaque-token",
			Direction: domain.Backward,
			AsOf:      &asOf,
			Limit:     1,
		}
		if !reflect.DeepEqual(repo.listQuery, want) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, repo.listQuery)
		}
	})

	t.Run("should walk forward by default and accept direction=forward", func(t *testing.T) {
		for _, query := range []string{"", "?direction=forward"} {
			repo := &stubTrafficRepository{}
			server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
			response := httptest.NewRecorder()

			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/traffic"+query, nil))

			if response.Code != http.StatusOK || repo.listQuery.Direction != domain.Forward || repo.listQuery.AsOf != nil {
				t.Fatalf("\n%q wanted:\nforward with no as_of\ngot:\n%d %+v", query, response.Code, repo.listQuery)
			}
		}
	})

	t.Run("should report whether the traffic index is complete", func(t *testing.T) {
		for _, test := range []struct {
			incomplete bool
			want       string
		}{
			{incomplete: true, want: "{\"items\":[],\"next_cursor\":null,\"prev_cursor\":null,\"as_of\":null,\"index\":{\"complete\":false}}\n"},
			{incomplete: false, want: "{\"items\":[],\"next_cursor\":null,\"prev_cursor\":null,\"as_of\":null,\"index\":{\"complete\":true}}\n"},
		} {
			repo := &stubTrafficRepository{indexIncomplete: test.incomplete}
			server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
			request := httptest.NewRequest(http.MethodGet, "/traffic", nil)
			response := httptest.NewRecorder()

			server.ServeHTTP(response, request)

			if response.Code != http.StatusOK {
				t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
			}
			if got := response.Body.String(); got != test.want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", test.want, got)
			}
		}
	})

	t.Run("should return 500 when listing fails", func(t *testing.T) {
		repo := &stubTrafficRepository{listErr: errors.New("disk I/O error")}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusInternalServerError {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusInternalServerError, response.Code)
		}
		if want := "{\"error\":\"internal_server_error\"}\n"; response.Body.String() != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, response.Body.String())
		}
	})

	t.Run("should pass an empty query when q is missing", func(t *testing.T) {
		repo := &stubTrafficRepository{listQuery: domain.TrafficQuery{Text: "unset"}}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if repo.listQuery.Text != "" {
			t.Fatalf("\nwanted:\nempty query\ngot:\n%s", repo.listQuery.Text)
		}
	})

	t.Run("should return 400 invalid_query with the message and position of a query error", func(t *testing.T) {
		repo := &stubTrafficRepository{listErr: &domain.QueryError{Message: `unknown field "stauts"`, Position: 1}}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic?q="+url.QueryEscape("stauts = 5"), nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusBadRequest, response.Code)
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got)
		}
		want := "{\"error\":\"invalid_query\",\"message\":\"unknown field \\\"stauts\\\"\",\"position\":1}\n"
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should reject removed list parameters naming the query clause", func(t *testing.T) {
		tests := []struct {
			raw  string
			want string
		}{
			{raw: "host=example.com", want: "{\"error\":\"invalid_query\",\"message\":\"the host parameter was removed; use q=host = \\\"example.com\\\"\"}\n"},
			{raw: "method=POST", want: "{\"error\":\"invalid_query\",\"message\":\"the method parameter was removed; use q=method = \\\"POST\\\"\"}\n"},
			{raw: "path=/api", want: "{\"error\":\"invalid_query\",\"message\":\"the path parameter was removed; use q=path = \\\"/api*\\\"\"}\n"},
			{raw: "status_code=200", want: "{\"error\":\"invalid_query\",\"message\":\"the status_code parameter was removed; use q=status_code = 200\"}\n"},
			{raw: "status_code=abc", want: "{\"error\":\"invalid_query\",\"message\":\"the status_code parameter was removed; use q=status_code = 200\"}\n"},
			{raw: "host=", want: "{\"error\":\"invalid_query\",\"message\":\"the host parameter was removed; use q=host = \\\"example.com\\\"\"}\n"},
			{raw: "q=x&host=a.com", want: "{\"error\":\"invalid_query\",\"message\":\"the host parameter was removed; use q=host = \\\"a.com\\\"\"}\n"},
		}
		for _, test := range tests {
			repo := &stubTrafficRepository{}
			server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
			request := httptest.NewRequest(http.MethodGet, "/traffic?"+test.raw, nil)
			response := httptest.NewRecorder()

			server.ServeHTTP(response, request)

			if response.Code != http.StatusBadRequest {
				t.Fatalf("\n%s wanted:\n%d\ngot:\n%d", test.raw, http.StatusBadRequest, response.Code)
			}
			if got := response.Body.String(); got != test.want {
				t.Fatalf("\n%s wanted:\n%s\ngot:\n%s", test.raw, test.want, got)
			}
			if repo.listed {
				t.Fatalf("\n%s wanted:\nno repository call\ngot:\ncall", test.raw)
			}
		}
	})

	t.Run("should suggest a query clause that finds the traffic the removed parameter named", func(t *testing.T) {
		connection, err := db.New(filepath.Join(t.TempDir(), "suggest.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("opening project: %v", err)
		}
		repo := db.NewProxyRepo(connection)
		t.Cleanup(func() { repo.Close() })
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})

		for _, test := range []struct {
			parameter string
			value     string
			request   domain.ProxyRequest
		}{
			{parameter: "host", value: `a"b\c.example`, request: domain.ProxyRequest{Method: "GET", Host: `a"b\c.example`, Path: "/"}},
			{parameter: "host", value: "ünï.example", request: domain.ProxyRequest{Method: "GET", Host: "ünï.example", Path: "/"}},
			{parameter: "host", value: "tab\there\\n", request: domain.ProxyRequest{Method: "GET", Host: "tab\there\\n", Path: "/"}},
			{parameter: "host", value: "ctl\x01'x", request: domain.ProxyRequest{Method: "GET", Host: "ctl\x01'x", Path: "/"}},
			{parameter: "method", value: `G"E\T`, request: domain.ProxyRequest{Method: `G"E\T`, Host: "method.example", Path: "/"}},
			{parameter: "path", value: `/a"b\c/ü`, request: domain.ProxyRequest{Method: "GET", Host: "path.example", Path: `/a"b\c/ü/rest`}},
		} {
			id, err := uuid.NewV7()
			if err != nil {
				t.Fatalf("creating uuid: %v", err)
			}
			test.request.ID, test.request.Scheme, test.request.RequestedAt = id, "https", time.Now()
			if err := repo.InsertRequest(&test.request); err != nil {
				t.Fatalf("inserting %s: %v", test.value, err)
			}

			removed := requestListener(t, server, http.MethodGet, "/traffic?"+url.Values{test.parameter: {test.value}}.Encode(), "")
			var body struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal(removed.Body.Bytes(), &body); err != nil {
				t.Fatalf("decoding %s: %v", removed.Body.String(), err)
			}
			_, clause, found := strings.Cut(body.Message, "use q=")
			if !found {
				t.Fatalf("\nwanted:\na suggested clause\ngot:\n%s", body.Message)
			}

			listed := requestListener(t, server, http.MethodGet, "/traffic?"+url.Values{"q": {clause}}.Encode(), "")
			var list struct {
				Items []struct {
					ID uuid.UUID `json:"id"`
				} `json:"items"`
			}
			if err := json.Unmarshal(listed.Body.Bytes(), &list); err != nil || listed.Code != http.StatusOK {
				t.Fatalf("\nwanted:\nthe suggested clause %s to parse\ngot:\n%d %s", clause, listed.Code, listed.Body.String())
			}
			if len(list.Items) != 1 || list.Items[0].ID != id {
				t.Fatalf("\nwanted:\n%s to find %s\ngot:\n%s", clause, id, listed.Body.String())
			}
		}
	})

	t.Run("should ignore unknown query parameters", func(t *testing.T) {
		repo := &stubTrafficRepository{}
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		request := httptest.NewRequest(http.MethodGet, "/traffic?search=secret", nil)
		response := httptest.NewRecorder()

		server.ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, response.Code)
		}
		if repo.listQuery.Text != "" {
			t.Fatalf("\nwanted:\nempty query\ngot:\n%s", repo.listQuery.Text)
		}
	})
}

func TestServiceStatusRunID(t *testing.T) {
	t.Parallel()

	readRunID := func(t *testing.T, server *Server) string {
		t.Helper()
		response := requestListener(t, server, http.MethodGet, "/service/status", "")
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d %s", http.StatusOK, response.Code, response.Body.String())
		}
		var status struct {
			RunID *string `json:"run_id"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
			t.Fatalf("decoding status: %v", err)
		}
		if status.RunID == nil {
			t.Fatalf("\nwanted:\nrun_id\ngot:\n%s", response.Body.String())
		}
		return *status.RunID
	}

	t.Run("should report one opaque run_id for every read from one process", func(t *testing.T) {
		server := NewServer(&marasi.Proxy{}, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, nil, func() {}, "dev", "default", "/work/scratchpad.marasi")
		first := readRunID(t, server)
		second := readRunID(t, server)
		if first == "" || strings.Contains(first, ".") {
			t.Fatalf("\nwanted:\nnon-empty run_id without '.'\ngot:\n%q", first)
		}
		if first != second || first != server.RunID() {
			t.Fatalf("\nwanted:\nthe same run_id\ngot:\n%q, %q, accessor %q", first, second, server.RunID())
		}
		other := NewServer(&marasi.Proxy{}, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, nil, func() {}, "dev", "default", "/work/scratchpad.marasi")
		if other.RunID() != first {
			t.Fatalf("\nwanted:\nthe process run_id %q\ngot:\n%q", first, other.RunID())
		}
	})
}
