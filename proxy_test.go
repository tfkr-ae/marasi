package marasi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

type sessionTestReadWriteCloser struct {
	bytes.Buffer
}

func (c *sessionTestReadWriteCloser) Close() error {
	return nil
}

type sessionTestErrorReader struct {
	err error
}

type errorCloser struct {
	err error
}

func (closer *errorCloser) Close() error { return closer.err }

type testArmoryTrafficRepository struct {
	domain.TrafficRepository
	inserted []*domain.ProxyRequest
	err      error
}

type testArmoryEntryRepository struct {
	domain.ArmoryRepository
	entries []*domain.ArmoryEntry
	err     error
}

type testProxyArmoryService struct {
	ArmoryService
	repository domain.ArmoryRepository
	active     []uuid.UUID
}

func (service *testProxyArmoryService) ActiveRunIDs() []uuid.UUID {
	return service.active
}

func (service *testProxyArmoryService) Shutdown() {}

// liveArmoryRun gives the proxy an Armory with runID live, so a request
// naming it is taken as the run's.
func liveArmoryRun(runID uuid.UUID) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.Armory = &testProxyArmoryService{active: []uuid.UUID{runID}}
		return nil
	}
}

func (repository *testArmoryTrafficRepository) InsertRequest(request *domain.ProxyRequest) error {
	if repository.err != nil {
		return repository.err
	}
	repository.inserted = append(repository.inserted, request)
	return nil
}

func (repository *testArmoryEntryRepository) CreateArmoryEntry(entry *domain.ArmoryEntry) error {
	if repository.err != nil {
		return repository.err
	}
	repository.entries = append(repository.entries, entry)
	return nil
}

func (service *testProxyArmoryService) Repo() domain.ArmoryRepository {
	return service.repository
}

func TestProxy_SendArmoryRequest(t *testing.T) {
	t.Parallel()

	t.Run("should send the raw text through the proxy with armory correlation", func(t *testing.T) {
		runID := uuid.Must(uuid.NewV7())
		origin := newWireOrigin(t)
		h := startLaunchHarness(t, liveArmoryRun(runID))
		raw := "POST /submit HTTP/1.1\r\nHost: " + origin.addr + "\r\ncontent-length: 100\r\n\r\npayload"

		if err := h.proxy.SendArmoryRequest(context.Background(), raw, runID, false); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		got := origin.received(t)
		_, body, _ := strings.Cut(got, "\r\n\r\n")
		if !strings.HasPrefix(got, "POST /submit HTTP/1.1\r\n") || body != "payload" || !slices.Equal(headerLines(got, "Content-Length"), []string{"7"}) {
			t.Fatalf("\nwanted:\nPOST /submit with Content-Length 7 and body payload\ngot:\n%q", got)
		}
		if lines := headerLines(got, armoryRunIDHeader); lines != nil {
			t.Fatalf("\nwanted:\nno armory run id line upstream\ngot:\n%q", lines)
		}
		select {
		case stored := <-h.requests:
			if fmt.Sprint(stored.Metadata["armory_run_id"]) != runID.String() {
				t.Fatalf("\nwanted:\narmory_run_id %s\ngot:\n%v", runID, stored.Metadata)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the stored request")
		}
	})

	t.Run("should use HTTPS when configured", func(t *testing.T) {
		received := make(chan *http.Request, 1)
		origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received <- r
			w.WriteHeader(http.StatusNoContent)
		}))
		defer origin.Close()
		h := startViewHarness(t, viewHarnessConfig{secureOrigin: true})
		raw := "GET /secure HTTP/1.1\r\nHost: " + strings.TrimPrefix(origin.URL, "https://") + "\r\n\r\n"

		if err := h.proxy.SendArmoryRequest(context.Background(), raw, uuid.Must(uuid.NewV7()), true); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		select {
		case r := <-received:
			if r.URL.Path != "/secure" || r.TLS == nil {
				t.Fatalf("\nwanted:\n/secure over TLS\ngot:\n%s, TLS %v", r.URL.Path, r.TLS != nil)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the origin")
		}
	})

	t.Run("should cancel an in-flight request", func(t *testing.T) {
		started := make(chan struct{})
		hung, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening for the origin: %v", err)
		}
		defer hung.Close()
		go func() {
			conn, err := hung.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			close(started)
			_, _ = io.Copy(io.Discard, conn)
		}()
		h := startLaunchHarness(t)
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			result <- h.proxy.SendArmoryRequest(ctx, "GET / HTTP/1.1\r\nHost: "+hung.Addr().String()+"\r\n\r\n", uuid.Must(uuid.NewV7()), false)
		}()

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("\nwanted:\nrequest to start\ngot:\ntimeout")
		}
		cancel()

		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", context.Canceled, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("\nwanted:\ncancelled request\ngot:\ntimeout")
		}
	})

	t.Run("should return an error for invalid input", func(t *testing.T) {
		runID := uuid.Must(uuid.NewV7())
		tests := []struct {
			name  string
			ctx   context.Context
			raw   string
			runID uuid.UUID
			want  string
		}{
			{name: "missing context", raw: "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n", runID: runID, want: "request context is required"},
			{name: "missing run ID", ctx: context.Background(), raw: "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n", want: "armory run ID is required"},
			{name: "malformed request", ctx: context.Background(), raw: "malformed", runID: runID, want: "reading http request"},
			{name: "missing host", ctx: context.Background(), raw: "GET / HTTP/1.1\r\n\r\n", runID: runID, want: "host header not found or is empty"},
		}

		proxy := &Proxy{}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				err := proxy.SendArmoryRequest(test.ctx, test.raw, test.runID, false)
				if err == nil {
					t.Fatal("\nwanted:\nerror\ngot:\nnil")
				}
				if !strings.Contains(err.Error(), test.want) {
					t.Fatalf("\nwanted:\nerror containing %q\ngot:\n%v", test.want, err)
				}
			})
		}
	})

	t.Run("should fail when the proxy listener is not running", func(t *testing.T) {
		err := (&Proxy{}).SendArmoryRequest(context.Background(), "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n", uuid.Must(uuid.NewV7()), false)
		if err == nil || !strings.Contains(err.Error(), "sending armory request") {
			t.Fatalf("\nwanted:\nerror containing 'sending armory request'\ngot:\n%v", err)
		}
	})
}

func TestProxy_WriteToDBArmoryEntry(t *testing.T) {
	t.Run("should link an inserted request to its armory run", func(t *testing.T) {
		runID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating run uuid: %v", err)
		}
		requestID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating request uuid: %v", err)
		}
		trafficRepository := &testArmoryTrafficRepository{}
		armoryRepository := &testArmoryEntryRepository{}
		proxy := &Proxy{
			TrafficRepo:    trafficRepository,
			Armory:         &testProxyArmoryService{repository: armoryRepository},
			DBWriteChannel: make(chan any, 1),
		}
		request := &domain.ProxyRequest{ID: requestID, Metadata: map[string]any{"armory_run_id": runID}}
		proxy.DBWriteChannel <- request
		close(proxy.DBWriteChannel)

		proxy.WriteToDB()

		if len(trafficRepository.inserted) != 1 || trafficRepository.inserted[0] != request {
			t.Fatalf("\nwanted:\ninserted request\ngot:\n%v", trafficRepository.inserted)
		}
		want := []*domain.ArmoryEntry{{RunID: runID, RequestID: requestID}}
		if !reflect.DeepEqual(armoryRepository.entries, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, armoryRepository.entries)
		}
	})

	t.Run("should not link a request that could not be inserted", func(t *testing.T) {
		runID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating run uuid: %v", err)
		}
		trafficRepository := &testArmoryTrafficRepository{err: errors.New("insert failed")}
		armoryRepository := &testArmoryEntryRepository{}
		proxy := &Proxy{
			TrafficRepo:    trafficRepository,
			Armory:         &testProxyArmoryService{repository: armoryRepository},
			DBWriteChannel: make(chan any, 1),
		}
		proxy.DBWriteChannel <- &domain.ProxyRequest{Metadata: map[string]any{"armory_run_id": runID}}
		close(proxy.DBWriteChannel)

		proxy.WriteToDB()

		if len(armoryRepository.entries) != 0 {
			t.Fatalf("\nwanted:\n0 armory entries\ngot:\n%d", len(armoryRepository.entries))
		}
	})

	t.Run("should log an armory linking failure and continue", func(t *testing.T) {
		runID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating run uuid: %v", err)
		}
		trafficRepository := &testArmoryTrafficRepository{}
		armoryRepository := &testArmoryEntryRepository{err: errors.New("link failed")}
		var logs strings.Builder
		previousOutput := log.Writer()
		log.SetOutput(&logs)
		defer log.SetOutput(previousOutput)
		proxy := &Proxy{
			TrafficRepo:    trafficRepository,
			Armory:         &testProxyArmoryService{repository: armoryRepository},
			DBWriteChannel: make(chan any, 2),
		}
		proxy.DBWriteChannel <- &domain.ProxyRequest{Metadata: map[string]any{"armory_run_id": runID}}
		proxy.DBWriteChannel <- &domain.ProxyRequest{Metadata: make(map[string]any)}
		close(proxy.DBWriteChannel)

		proxy.WriteToDB()

		if !strings.Contains(logs.String(), "linking request to armory run: link failed") {
			t.Fatalf("\nwanted:\nlog containing 'linking request to armory run: link failed'\ngot:\n%s", logs.String())
		}
		if len(trafficRepository.inserted) != 2 {
			t.Fatalf("\nwanted:\n2 inserted requests\ngot:\n%d", len(trafficRepository.inserted))
		}
	})

	t.Run("should log missing armory dependencies", func(t *testing.T) {
		runID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating run uuid: %v", err)
		}

		tests := []struct {
			name    string
			service ArmoryService
			want    string
		}{
			{name: "missing service", want: "armory service is not configured"},
			{name: "missing repository", service: &testProxyArmoryService{}, want: "armory repository is not configured"},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				var logs strings.Builder
				previousOutput := log.Writer()
				log.SetOutput(&logs)
				defer log.SetOutput(previousOutput)
				proxy := &Proxy{
					TrafficRepo:    &testArmoryTrafficRepository{},
					Armory:         test.service,
					DBWriteChannel: make(chan any, 1),
				}
				proxy.DBWriteChannel <- &domain.ProxyRequest{Metadata: map[string]any{"armory_run_id": runID}}
				close(proxy.DBWriteChannel)

				proxy.WriteToDB()

				if !strings.Contains(logs.String(), test.want) {
					t.Fatalf("\nwanted:\nlog containing %q\ngot:\n%s", test.want, logs.String())
				}
			})
		}
	})
}

func TestProxy_WriteToDBLog(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		withCallback bool
	}{
		{name: "should persist a log without a callback"},
		{name: "should deliver a log to a configured callback", withCallback: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			dbConnection, err := db.New(":memory:", logger)
			if err != nil {
				t.Fatalf("creating in-memory database: %v", err)
			}
			repository := db.NewProxyRepo(dbConnection)
			t.Cleanup(func() { repository.Close() })
			entry := &domain.Log{
				ID:        uuid.New(),
				Timestamp: time.Now(),
				Level:     "INFO",
				Message:   "listener started",
			}
			var received domain.Log
			proxy := &Proxy{
				LogRepo:        repository,
				DBWriteChannel: make(chan any, 1),
			}
			if test.withCallback {
				proxy.OnLog = func(log domain.Log) error {
					received = log
					return nil
				}
			}
			proxy.DBWriteChannel <- entry
			close(proxy.DBWriteChannel)

			proxy.WriteToDB()

			logs, err := repository.GetLogs()
			if err != nil {
				t.Fatalf("getting persisted logs: %v", err)
			}
			if len(logs) != 1 || logs[0].ID != entry.ID {
				t.Fatalf("\nwanted:\npersisted log %s\ngot:\n%v", entry.ID, logs)
			}
			if test.withCallback && received.ID != entry.ID {
				t.Fatalf("\nwanted:\ncallback log %s\ngot:\n%v", entry.ID, received)
			}
		})
	}
}

func TestProxy_WriteToDBCheckpointHookLog(t *testing.T) {
	t.Parallel()

	t.Run("should persist a checkpoint extension Lua error before its request is stored", func(t *testing.T) {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		dbConnection, err := db.New(":memory:", logger)
		if err != nil {
			t.Fatalf("creating in-memory database: %v", err)
		}
		repository := db.NewProxyRepo(dbConnection)
		t.Cleanup(func() { repository.Close() })

		proxy := newTestProxy(t, testExtensions["checkpoint"])
		proxy.LogRepo = repository
		updateExtension(t, proxy, "checkpoint", `
			function interceptRequest(request) error("request boom") end
			function interceptResponse(response) error("response boom") end
		`)
		pair := NewTestPair(httptest.NewRequest(http.MethodGet, "https://marasi.app", nil))
		if err := SetupRequestModifier(proxy, pair); err != nil {
			t.Fatalf("running SetupRequestModifier : %v", err)
		}
		reqID := pair.ID

		if err := CheckpointRequestModifier(proxy, pair); err != nil {
			t.Fatalf("wanted: nil\ngot: %v", err)
		}
		pair.Response = &http.Response{Header: make(http.Header), Request: pair.Request}
		if err := CheckpointResponseModifier(proxy, pair); err != nil {
			t.Fatalf("wanted: nil\ngot: %v", err)
		}
		close(proxy.DBWriteChannel)
		proxy.WriteToDB()

		logs, err := repository.GetLogs()
		if err != nil {
			t.Fatalf("getting persisted logs: %v", err)
		}
		if len(logs) != 2 {
			t.Fatalf("\nwanted:\n2 persisted logs\ngot:\n%v", logs)
		}
		for _, entry := range logs {
			if entry.ExtensionID == nil || *entry.ExtensionID != testExtensions["checkpoint"].ID {
				t.Fatalf("\nwanted:\nextension %s\ngot:\n%v", testExtensions["checkpoint"].ID, entry.ExtensionID)
			}
			if entry.Context["request_id"] != reqID.String() {
				t.Fatalf("\nwanted:\nrequest_id %s\ngot:\n%v", reqID, entry.Context)
			}
		}
	})
}

func TestProxy_ClientDisconnectInterruptsRequestHook(t *testing.T) {
	t.Parallel()

	for _, request := range []string{
		"GET %s/held HTTP/1.1\r\nHost: %s\r\n\r\n",
		"POST %s/held HTTP/1.1\r\nHost: %s\r\nContent-Length: 4\r\n\r\nbody",
	} {
		method := strings.Fields(request)[0]
		t.Run(method+" should not reach the origin after its client disconnects during processRequest", func(t *testing.T) {
			var hits atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
			}))
			defer origin.Close()

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			dbConnection, err := db.New(":memory:", logger)
			if err != nil {
				t.Fatalf("creating in-memory database: %v", err)
			}
			repository := db.NewProxyRepo(dbConnection)
			defaultExtensions, err := repository.GetExtensions()
			if err != nil {
				repository.Close()
				t.Fatalf("getting default extensions: %v", err)
			}
			proxy, err := New(
				WithConfigDir(t.TempDir()),
				WithDefaultRepositories(repository),
				WithExtensions(defaultExtensions),
				WithRequestHandler(func(domain.ProxyRequest) error { return nil }),
				WithResponseHandler(func(domain.ProxyResponse) error { return nil }),
				WithLogHandler(func(domain.Log) error { return nil }),
				WithBasePipeline(),
				WithDefaultModifierPipeline(),
			)
			if err != nil {
				repository.Close()
				t.Fatalf("creating proxy: %v", err)
			}
			workshop, ok := proxy.GetExtension("workshop")
			if !ok {
				t.Fatal("getting workshop extension")
			}
			if err := workshop.ExecuteLua(`function processRequest(request) print("entered") while true do end end`); err != nil {
				t.Fatalf("updating workshop: %v", err)
			}
			// Cleanup cancels the runtime, so a hook the disconnect missed cannot block proxy.Close.
			workshop.ExecutionContext, workshop.CancelExecution = context.WithCancel(context.Background())
			entered := make(chan struct{})
			var once sync.Once
			workshop.OnLog = func(extensions.ExtensionLog) error {
				once.Do(func() { close(entered) })
				return nil
			}

			proxyListener, err := proxy.GetListener("127.0.0.1", "0")
			if err != nil {
				proxy.Close()
				t.Fatalf("creating proxy listener: %v", err)
			}
			serveResult := make(chan error, 1)
			go func() { serveResult <- proxy.Serve(proxyListener) }()
			defer func() {
				workshop.CancelExecution()
				proxy.Close()
				select {
				case <-serveResult:
				case <-time.After(5 * time.Second):
				}
			}()

			client, err := net.Dial("tcp", net.JoinHostPort(proxy.Addr, proxy.Port))
			if err != nil {
				t.Fatalf("dialing proxy: %v", err)
			}
			originHost := strings.TrimPrefix(origin.URL, "http://")
			if _, err := fmt.Fprintf(client, request, origin.URL, originHost); err != nil {
				t.Fatalf("writing request: %v", err)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("processRequest did not enter Lua")
			}

			client.Close()

			interrupted := make(chan error, 1)
			go func() { interrupted <- workshop.ExecuteLua("probe = true") }()
			select {
			case err := <-interrupted:
				if err != nil {
					t.Fatalf("running Lua after the hook: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("client disconnect did not interrupt processRequest")
			}
			time.Sleep(200 * time.Millisecond)
			if got := hits.Load(); got != 0 {
				t.Fatalf("origin received %d requests after its client disconnected", got)
			}
		})
	}
}

// checkpointAbandonHarness is a served proxy with Checkpoint and traffic callbacks
// reported on channels.
type checkpointAbandonHarness struct {
	proxy     *Proxy
	origin    *httptest.Server
	hits      atomic.Int32
	held      chan domain.CheckpointItem
	abandoned chan domain.CheckpointItem
	requests  chan domain.ProxyRequest
	responses chan domain.ProxyResponse
}

func newCheckpointAbandonHarness(t *testing.T, onHeld func(*checkpointAbandonHarness, domain.CheckpointItem)) *checkpointAbandonHarness {
	t.Helper()
	harness := &checkpointAbandonHarness{
		held:      make(chan domain.CheckpointItem, 4),
		abandoned: make(chan domain.CheckpointItem, 4),
		requests:  make(chan domain.ProxyRequest, 4),
		responses: make(chan domain.ProxyResponse, 4),
	}
	harness.origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		harness.hits.Add(1)
		io.WriteString(w, "origin")
	}))
	t.Cleanup(harness.origin.Close)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dbConnection, err := db.New(":memory:", logger)
	if err != nil {
		t.Fatalf("creating in-memory database: %v", err)
	}
	repository := db.NewProxyRepo(dbConnection)
	defaultExtensions, err := repository.GetExtensions()
	if err != nil {
		repository.Close()
		t.Fatalf("getting default extensions: %v", err)
	}
	proxy, err := New(
		WithConfigDir(t.TempDir()),
		WithDefaultRepositories(repository),
		WithExtensions(defaultExtensions),
		WithRequestHandler(func(req domain.ProxyRequest) error {
			harness.requests <- req
			return nil
		}),
		WithResponseHandler(func(res domain.ProxyResponse) error {
			harness.responses <- res
			return nil
		}),
		WithLogHandler(func(domain.Log) error { return nil }),
		WithInterceptHandler(func(item domain.CheckpointItem) error {
			if onHeld != nil {
				onHeld(harness, item)
			}
			harness.held <- item
			return nil
		}),
		WithCheckpointAbandonedHandler(func(item domain.CheckpointItem) error {
			harness.abandoned <- item
			return nil
		}),
		WithBasePipeline(),
		WithDefaultModifierPipeline(),
	)
	if err != nil {
		repository.Close()
		t.Fatalf("creating proxy: %v", err)
	}
	harness.proxy = proxy

	proxyListener, err := proxy.GetListener("127.0.0.1", "0")
	if err != nil {
		proxy.Close()
		t.Fatalf("creating proxy listener: %v", err)
	}
	serveResult := make(chan error, 1)
	go func() { serveResult <- proxy.Serve(proxyListener) }()
	t.Cleanup(func() {
		proxy.Close()
		select {
		case <-serveResult:
		case <-time.After(5 * time.Second):
		}
	})
	return harness
}

// send dials the proxy and writes one GET for the origin. The caller owns the connection.
func (harness *checkpointAbandonHarness) send(t *testing.T) net.Conn {
	t.Helper()
	client, err := net.Dial("tcp", net.JoinHostPort(harness.proxy.Addr, harness.proxy.Port))
	if err != nil {
		t.Fatalf("dialing proxy: %v", err)
	}
	originHost := strings.TrimPrefix(harness.origin.URL, "http://")
	if _, err := fmt.Fprintf(client, "GET %s/held HTTP/1.1\r\nHost: %s\r\n\r\n", harness.origin.URL, originHost); err != nil {
		client.Close()
		t.Fatalf("writing request: %v", err)
	}
	return client
}

func receiveCheckpointItem(t *testing.T, items <-chan domain.CheckpointItem, what string) domain.CheckpointItem {
	t.Helper()
	select {
	case item := <-items:
		return item
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return domain.CheckpointItem{}
	}
}

func TestProxy_CheckpointHoldEndsWhenClientLeaves(t *testing.T) {
	t.Parallel()

	t.Run("should abandon a held request and never reach the origin", func(t *testing.T) {
		harness := newCheckpointAbandonHarness(t, nil)
		harness.proxy.SetIntercept(true)

		client := harness.send(t)
		held := receiveCheckpointItem(t, harness.held, "the request hold")
		client.Close()

		abandoned := receiveCheckpointItem(t, harness.abandoned, "the abandoned request")
		if abandoned.ID != held.ID || abandoned.Type != domain.CheckpointTypeRequest {
			t.Fatalf("\nwanted:\n%s %s\ngot:\n%s %s", held.ID, domain.CheckpointTypeRequest, abandoned.ID, abandoned.Type)
		}
		if items := harness.proxy.CheckpointItems(); len(items) != 0 {
			t.Fatalf("wanted no pending Checkpoint items\ngot: %v", items)
		}
		if err := harness.proxy.ForwardCheckpoint(held.ID, CheckpointForward{}); !errors.Is(err, ErrCheckpointNotFound) {
			t.Fatalf("wanted: %v\ngot: %v", ErrCheckpointNotFound, err)
		}
		time.Sleep(200 * time.Millisecond)
		if got := harness.hits.Load(); got != 0 {
			t.Fatalf("origin received %d requests after its client left", got)
		}
		select {
		case req := <-harness.requests:
			t.Fatalf("an abandoned request was written: %s", req.ID)
		default:
		}
	})

	t.Run("should abandon a held response and drop it", func(t *testing.T) {
		harness := newCheckpointAbandonHarness(t, nil)
		checkpoint, ok := harness.proxy.GetExtension("checkpoint")
		if !ok {
			t.Fatal("getting checkpoint extension")
		}
		if err := checkpoint.ExecuteLua(`function interceptResponse(response) return true end`); err != nil {
			t.Fatalf("updating checkpoint: %v", err)
		}

		client := harness.send(t)
		defer client.Close()
		held := receiveCheckpointItem(t, harness.held, "the response hold")
		if held.Type != domain.CheckpointTypeResponse {
			t.Fatalf("wanted: %s\ngot: %s", domain.CheckpointTypeResponse, held.Type)
		}
		client.Close()

		abandoned := receiveCheckpointItem(t, harness.abandoned, "the abandoned response")
		if abandoned.ID != held.ID || abandoned.Type != domain.CheckpointTypeResponse {
			t.Fatalf("\nwanted:\n%s %s\ngot:\n%s %s", held.ID, domain.CheckpointTypeResponse, abandoned.ID, abandoned.Type)
		}
		if items := harness.proxy.CheckpointItems(); len(items) != 0 {
			t.Fatalf("wanted no pending Checkpoint items\ngot: %v", items)
		}
		time.Sleep(200 * time.Millisecond)
		select {
		case res := <-harness.responses:
			t.Fatalf("an abandoned response was written: %s", res.ID)
		default:
		}
	})

	t.Run("should let a forward that resolved the item first stand", func(t *testing.T) {
		clients := make(chan net.Conn, 1)
		// The forward and the client leaving both happen before the hold waits,
		// so the hold sees its item resolved and its context cancelled at once.
		harness := newCheckpointAbandonHarness(t, func(harness *checkpointAbandonHarness, item domain.CheckpointItem) {
			// Only the request is held; its response passes through.
			harness.proxy.SetIntercept(false)
			if err := harness.proxy.ForwardCheckpoint(item.ID, CheckpointForward{}); err != nil {
				t.Errorf("forwarding: %v", err)
			}
			(<-clients).Close()
			time.Sleep(200 * time.Millisecond)
		})
		harness.proxy.SetIntercept(true)

		client := harness.send(t)
		defer client.Close()
		clients <- client
		held := receiveCheckpointItem(t, harness.held, "the request hold")

		select {
		case req := <-harness.requests:
			if req.ID != held.ID {
				t.Fatalf("wanted: %s\ngot: %s", held.ID, req.ID)
			}
			if dropped, _ := req.Metadata["dropped"].(bool); dropped {
				t.Fatal("a forwarded request was marked dropped")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the forwarded request was not written")
		}
		select {
		case item := <-harness.abandoned:
			t.Fatalf("a forwarded item was abandoned: %s", item.ID)
		case <-time.After(200 * time.Millisecond):
		}
	})
}

// webSocketCheckpointHarness is a served proxy in front of a WebSocket origin, with
// Checkpoint WebSocket holds, abandons, origin connections, and origin frames reported on channels.
type webSocketCheckpointHarness struct {
	proxy        *Proxy
	origin       *httptest.Server
	originConns  chan net.Conn
	originFrames chan marasiws.Frame
	originCloses chan marasiws.Frame
	held         chan domain.WebSocketMessage
	abandoned    chan domain.CheckpointItem
	messages     chan domain.WebSocketMessage
}

// newWebSocketCheckpointHarness serves a proxy whose origin sends serverPush, when set,
// right after its handshake. onHeld runs inside the WebSocket intercept callback.
func newWebSocketCheckpointHarness(
	t *testing.T,
	serverPush []byte,
	onHeld func(*webSocketCheckpointHarness, domain.WebSocketMessage),
) *webSocketCheckpointHarness {
	t.Helper()
	var frames []marasiws.Frame
	if serverPush != nil {
		frames = []marasiws.Frame{{Fin: true, Opcode: marasiws.OpText, Payload: serverPush}}
	}
	return newWebSocketCheckpointHarnessFrames(t, frames, onHeld)
}

// newWebSocketCheckpointHarnessFrames serves a proxy whose origin sends serverFrames
// right after its handshake, then reads client frames until the connection closes.
func newWebSocketCheckpointHarnessFrames(
	t *testing.T,
	serverFrames []marasiws.Frame,
	onHeld func(*webSocketCheckpointHarness, domain.WebSocketMessage),
) *webSocketCheckpointHarness {
	t.Helper()
	harness := &webSocketCheckpointHarness{
		originConns:  make(chan net.Conn, 4),
		originFrames: make(chan marasiws.Frame, 8),
		originCloses: make(chan marasiws.Frame, 1),
		held:         make(chan domain.WebSocketMessage, 4),
		abandoned:    make(chan domain.CheckpointItem, 4),
		messages:     make(chan domain.WebSocketMessage, 4),
	}
	harness.origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		connection, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer connection.Close()
		harness.originConns <- connection
		accept := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		fmt.Fprintf(
			buffered,
			"HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n\r\n",
			base64.StdEncoding.EncodeToString(accept[:]),
		)
		for _, frame := range serverFrames {
			_ = marasiws.WriteFrame(buffered, frame, false)
		}
		if err := buffered.Flush(); err != nil {
			return
		}
		for {
			frame, err := marasiws.ReadFrame(buffered)
			if err != nil {
				return
			}
			if frame.Opcode == marasiws.OpClose {
				harness.originCloses <- frame
				return
			}
			harness.originFrames <- frame
		}
	}))
	t.Cleanup(harness.origin.Close)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dbConnection, err := db.New(":memory:", logger)
	if err != nil {
		t.Fatalf("creating in-memory database: %v", err)
	}
	repository := db.NewProxyRepo(dbConnection)
	defaultExtensions, err := repository.GetExtensions()
	if err != nil {
		repository.Close()
		t.Fatalf("getting default extensions: %v", err)
	}
	proxy, err := New(
		WithConfigDir(t.TempDir()),
		WithDefaultRepositories(repository),
		WithExtensions(defaultExtensions),
		WithRequestHandler(func(domain.ProxyRequest) error { return nil }),
		WithResponseHandler(func(domain.ProxyResponse) error { return nil }),
		WithLogHandler(func(domain.Log) error { return nil }),
		WithWebSocketMessageHandler(func(message domain.WebSocketMessage) error {
			harness.messages <- message
			return nil
		}),
		WithWebSocketInterceptHandler(func(message domain.WebSocketMessage) error {
			if onHeld != nil {
				onHeld(harness, message)
			}
			harness.held <- message
			return nil
		}),
		WithCheckpointAbandonedHandler(func(item domain.CheckpointItem) error {
			harness.abandoned <- item
			return nil
		}),
		WithBasePipeline(),
		WithDefaultModifierPipeline(),
	)
	if err != nil {
		repository.Close()
		t.Fatalf("creating proxy: %v", err)
	}
	harness.proxy = proxy

	proxyListener, err := proxy.GetListener("127.0.0.1", "0")
	if err != nil {
		proxy.Close()
		t.Fatalf("creating proxy listener: %v", err)
	}
	serveResult := make(chan error, 1)
	go func() { serveResult <- proxy.Serve(proxyListener) }()
	t.Cleanup(func() {
		proxy.Close()
		select {
		case <-serveResult:
		case <-time.After(5 * time.Second):
		}
	})
	return harness
}

// open upgrades a client connection through the proxy. The caller owns the connection.
func (harness *webSocketCheckpointHarness) open(t *testing.T) (net.Conn, *bufio.ReadWriter) {
	t.Helper()
	client, err := net.Dial("tcp", net.JoinHostPort(harness.proxy.Addr, harness.proxy.Port))
	if err != nil {
		t.Fatalf("dialing proxy: %v", err)
	}
	if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		client.Close()
		t.Fatalf("setting client deadline: %v", err)
	}
	buffered := bufio.NewReadWriter(bufio.NewReader(client), bufio.NewWriter(client))
	fmt.Fprintf(
		buffered,
		"GET %s/socket HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n",
		harness.origin.URL,
		strings.TrimPrefix(harness.origin.URL, "http://"),
	)
	if err := buffered.Flush(); err != nil {
		client.Close()
		t.Fatalf("writing upgrade request: %v", err)
	}
	response, err := http.ReadResponse(buffered.Reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		client.Close()
		t.Fatalf("reading upgrade response: %v", err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		client.Close()
		t.Fatalf("wanted: %d\ngot: %d", http.StatusSwitchingProtocols, response.StatusCode)
	}
	return client, buffered
}

func writeClientText(t *testing.T, buffered *bufio.ReadWriter, payload string) {
	t.Helper()
	if err := marasiws.WriteFrame(buffered, marasiws.Frame{Fin: true, Opcode: marasiws.OpText, Payload: []byte(payload)}, true); err != nil {
		t.Fatalf("writing text frame: %v", err)
	}
	if err := buffered.Flush(); err != nil {
		t.Fatalf("flushing text frame: %v", err)
	}
}

func receiveHeldWebSocketMessage(t *testing.T, held <-chan domain.WebSocketMessage) domain.WebSocketMessage {
	t.Helper()
	select {
	case message := <-held:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the WebSocket hold")
		return domain.WebSocketMessage{}
	}
}

// assertWebSocketAbandoned checks that held was abandoned through the callback,
// left Checkpoint, and was recorded as dropped.
func assertWebSocketAbandoned(t *testing.T, harness *webSocketCheckpointHarness, held domain.WebSocketMessage) {
	t.Helper()
	abandoned := receiveCheckpointItem(t, harness.abandoned, "the abandoned WebSocket message")
	if abandoned.ID != held.ID || abandoned.Type != domain.CheckpointTypeWebSocket || abandoned.ConnectionID != held.ConnectionID {
		t.Fatalf("\nwanted:\n%s %s %s\ngot:\n%s %s %s",
			held.ID, domain.CheckpointTypeWebSocket, held.ConnectionID,
			abandoned.ID, abandoned.Type, abandoned.ConnectionID)
	}
	if items := harness.proxy.CheckpointItems(); len(items) != 0 {
		t.Fatalf("wanted no pending Checkpoint items\ngot: %v", items)
	}
	if err := harness.proxy.ForwardCheckpoint(held.ID, CheckpointForward{}); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("wanted: %v\ngot: %v", ErrCheckpointNotFound, err)
	}
	select {
	case message := <-harness.messages:
		if message.ID != held.ID || message.Metadata["dropped"] != true {
			t.Fatalf("\nwanted:\n%s dropped\ngot:\n%s dropped=%v", held.ID, message.ID, message.Metadata["dropped"])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the abandoned message record")
	}
}

func TestProxy_CheckpointWebSocketHoldEndsWhenConnectionCloses(t *testing.T) {
	t.Parallel()

	t.Run("should abandon a held client message when its client closes", func(t *testing.T) {
		harness := newWebSocketCheckpointHarness(t, nil, nil)
		harness.proxy.SetWebSocketIntercept(true)
		client, buffered := harness.open(t)
		defer client.Close()

		writeClientText(t, buffered, "held")
		held := receiveHeldWebSocketMessage(t, harness.held)
		client.Close()

		assertWebSocketAbandoned(t, harness, held)
		select {
		case frame := <-harness.originFrames:
			t.Fatalf("the origin received an abandoned message: %q", frame.Payload)
		case <-time.After(200 * time.Millisecond):
		}
	})

	t.Run("should abandon a held server message when its client closes", func(t *testing.T) {
		harness := newWebSocketCheckpointHarness(t, []byte("held"), nil)
		checkpoint, ok := harness.proxy.GetExtension("checkpoint")
		if !ok {
			t.Fatal("getting checkpoint extension")
		}
		if err := checkpoint.ExecuteLua(`function interceptWebSocketMessage(message) return true end`); err != nil {
			t.Fatalf("updating checkpoint: %v", err)
		}
		client, _ := harness.open(t)
		defer client.Close()

		held := receiveHeldWebSocketMessage(t, harness.held)
		if held.Direction != marasiws.DirectionFromServer {
			t.Fatalf("wanted: %s\ngot: %s", marasiws.DirectionFromServer, held.Direction)
		}
		client.Close()

		assertWebSocketAbandoned(t, harness, held)
	})

	t.Run("should keep a held close frame when its client closes after sending it", func(t *testing.T) {
		// A client that fails the connection sends its close frame and then closes the
		// TCP connection (RFC 6455 7.1.7), so that close must not drop the close frame.
		harness := newWebSocketCheckpointHarness(t, nil, nil)
		harness.proxy.SetWebSocketIntercept(true)
		client, buffered := harness.open(t)
		defer client.Close()

		closePayload := []byte{0x03, 0xef}
		if err := marasiws.WriteFrame(buffered, marasiws.Frame{Fin: true, Opcode: marasiws.OpClose, Payload: closePayload}, true); err != nil {
			t.Fatalf("writing close frame: %v", err)
		}
		if err := buffered.Flush(); err != nil {
			t.Fatalf("flushing close frame: %v", err)
		}
		held := receiveHeldWebSocketMessage(t, harness.held)
		if held.Opcode != int(marasiws.OpClose) {
			t.Fatalf("wanted held opcode: %d\ngot: %d", marasiws.OpClose, held.Opcode)
		}
		client.Close()
		select {
		case item := <-harness.abandoned:
			t.Fatalf("a held close frame was abandoned when its client closed: %s", item.ID)
		case <-time.After(200 * time.Millisecond):
		}
		if err := harness.proxy.ForwardCheckpoint(held.ID, CheckpointForward{}); err != nil {
			t.Fatalf("forwarding: %v", err)
		}

		select {
		case frame := <-harness.originCloses:
			if !bytes.Equal(frame.Payload, closePayload) {
				t.Fatalf("wanted: close %x\ngot: close %x", closePayload, frame.Payload)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the forwarded close frame did not reach the origin")
		}
	})

	t.Run("should keep a held client message when its client closes after a close frame", func(t *testing.T) {
		// A client failing the connection sends its close frame and then closes the TCP
		// connection (RFC 6455 7.1.7). It started closing rather than vanished, so the
		// message it sent before the close still reaches the origin, then the close.
		harness := newWebSocketCheckpointHarness(t, nil, nil)
		harness.proxy.SetWebSocketIntercept(true)
		client, buffered := harness.open(t)
		defer client.Close()

		closePayload := []byte{0x03, 0xea}
		for _, frame := range []marasiws.Frame{
			{Fin: true, Opcode: marasiws.OpText, Payload: []byte("echo")},
			{Fin: true, Opcode: marasiws.OpClose, Payload: closePayload},
		} {
			if err := marasiws.WriteFrame(buffered, frame, true); err != nil {
				t.Fatalf("writing frame: %v", err)
			}
		}
		if err := buffered.Flush(); err != nil {
			t.Fatalf("flushing frames: %v", err)
		}
		held := receiveHeldWebSocketMessage(t, harness.held)
		assertHeldPayload(t, held, "echo")
		client.Close()
		select {
		case item := <-harness.abandoned:
			t.Fatalf("a held message was abandoned when its client closed after a close frame: %s", item.ID)
		case <-time.After(200 * time.Millisecond):
		}
		if err := harness.proxy.ForwardCheckpoint(held.ID, CheckpointForward{}); err != nil {
			t.Fatalf("forwarding: %v", err)
		}
		heldClose := receiveHeldWebSocketMessage(t, harness.held)
		if err := harness.proxy.ForwardCheckpoint(heldClose.ID, CheckpointForward{}); err != nil {
			t.Fatalf("forwarding the close frame: %v", err)
		}

		select {
		case frame := <-harness.originFrames:
			if string(frame.Payload) != "echo" {
				t.Fatalf("wanted: %q\ngot: %q", "echo", frame.Payload)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the forwarded message did not reach the origin")
		}
		select {
		case frame := <-harness.originCloses:
			if !bytes.Equal(frame.Payload, closePayload) {
				t.Fatalf("wanted: close %x\ngot: close %x", closePayload, frame.Payload)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the forwarded close frame did not reach the origin")
		}
	})

	t.Run("should let a forward that resolved the message first stand", func(t *testing.T) {
		clients := make(chan net.Conn, 1)
		// The forward lands before the client leaves, so the close finds nothing to abandon.
		harness := newWebSocketCheckpointHarness(t, nil, func(harness *webSocketCheckpointHarness, message domain.WebSocketMessage) {
			if err := harness.proxy.ForwardCheckpoint(message.ID, CheckpointForward{}); err != nil {
				t.Errorf("forwarding: %v", err)
			}
			(<-clients).Close()
		})
		harness.proxy.SetWebSocketIntercept(true)
		client, buffered := harness.open(t)
		defer client.Close()
		clients <- client

		writeClientText(t, buffered, "forwarded")
		held := receiveHeldWebSocketMessage(t, harness.held)

		select {
		case frame := <-harness.originFrames:
			if string(frame.Payload) != "forwarded" {
				t.Fatalf("wanted: %q\ngot: %q", "forwarded", frame.Payload)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the forwarded message did not reach the origin")
		}
		select {
		case message := <-harness.messages:
			if message.ID != held.ID || message.Metadata["dropped"] == true {
				t.Fatalf("\nwanted:\n%s forwarded\ngot:\n%s dropped=%v", held.ID, message.ID, message.Metadata["dropped"])
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the forwarded message record")
		}
		select {
		case item := <-harness.abandoned:
			t.Fatalf("a forwarded message was abandoned: %s", item.ID)
		case <-time.After(200 * time.Millisecond):
		}
	})
}

// holdServerMessages makes Checkpoint hold every WebSocket message, server messages included.
func holdServerMessages(t *testing.T, harness *webSocketCheckpointHarness) {
	t.Helper()
	checkpoint, ok := harness.proxy.GetExtension("checkpoint")
	if !ok {
		t.Fatal("getting checkpoint extension")
	}
	if err := checkpoint.ExecuteLua(`function interceptWebSocketMessage(message) return true end`); err != nil {
		t.Fatalf("updating checkpoint: %v", err)
	}
}

func receiveOriginConnection(t *testing.T, harness *webSocketCheckpointHarness) net.Conn {
	t.Helper()
	select {
	case connection := <-harness.originConns:
		return connection
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the origin connection")
		return nil
	}
}

// clientTextFrames reads the client until its connection ends and returns the text it received.
func clientTextFrames(t *testing.T, client net.Conn, buffered *bufio.ReadWriter) []string {
	t.Helper()
	if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting client read deadline: %v", err)
	}
	var texts []string
	for {
		frame, err := marasiws.ReadFrame(buffered.Reader)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				t.Fatal("the client connection stayed open after its origin closed")
			}
			return texts
		}
		if frame.Opcode == marasiws.OpText {
			texts = append(texts, string(frame.Payload))
		}
		if frame.Opcode == marasiws.OpClose {
			return texts
		}
	}
}

func TestProxy_CheckpointWebSocketHoldEndsWhenOriginCloses(t *testing.T) {
	t.Parallel()

	t.Run("should abandon a held server message when its origin closes", func(t *testing.T) {
		harness := newWebSocketCheckpointHarness(t, []byte("held"), nil)
		holdServerMessages(t, harness)
		client, buffered := harness.open(t)
		defer client.Close()
		origin := receiveOriginConnection(t, harness)

		held := receiveHeldWebSocketMessage(t, harness.held)
		if held.Direction != marasiws.DirectionFromServer {
			t.Fatalf("wanted: %s\ngot: %s", marasiws.DirectionFromServer, held.Direction)
		}
		origin.Close()

		assertWebSocketAbandoned(t, harness, held)
		if texts := clientTextFrames(t, client, buffered); len(texts) != 0 {
			t.Fatalf("the client received an abandoned message: %q", texts)
		}
	})

	t.Run("should abandon a held client message when its origin closes", func(t *testing.T) {
		harness := newWebSocketCheckpointHarness(t, nil, nil)
		harness.proxy.SetWebSocketIntercept(true)
		client, buffered := harness.open(t)
		defer client.Close()
		origin := receiveOriginConnection(t, harness)

		writeClientText(t, buffered, "held")
		held := receiveHeldWebSocketMessage(t, harness.held)
		origin.Close()

		assertWebSocketAbandoned(t, harness, held)
		select {
		case frame := <-harness.originFrames:
			t.Fatalf("the origin received an abandoned message: %q", frame.Payload)
		case <-time.After(200 * time.Millisecond):
		}
	})

	t.Run("should keep a held close frame when its origin closes after sending it", func(t *testing.T) {
		// RFC 6455 has the server close the TCP connection right after its close frame,
		// so that close ends the handshake rather than leaving the hold.
		closeFrame := marasiws.Frame{Fin: true, Opcode: marasiws.OpClose, Payload: []byte{0x03, 0xe8}}
		harness := newWebSocketCheckpointHarnessFrames(t, []marasiws.Frame{closeFrame}, nil)
		holdServerMessages(t, harness)
		client, buffered := harness.open(t)
		defer client.Close()
		origin := receiveOriginConnection(t, harness)

		held := receiveHeldWebSocketMessage(t, harness.held)
		if held.Opcode != int(marasiws.OpClose) {
			t.Fatalf("wanted held opcode: %d\ngot: %d", marasiws.OpClose, held.Opcode)
		}
		origin.Close()
		select {
		case item := <-harness.abandoned:
			t.Fatalf("a held close frame was abandoned when its origin closed: %s", item.ID)
		case <-time.After(200 * time.Millisecond):
		}
		if err := harness.proxy.ForwardCheckpoint(held.ID, CheckpointForward{}); err != nil {
			t.Fatalf("forwarding: %v", err)
		}

		if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatalf("setting client read deadline: %v", err)
		}
		frame, err := marasiws.ReadFrame(buffered.Reader)
		if err != nil {
			t.Fatalf("reading the close frame: %v", err)
		}
		if frame.Opcode != marasiws.OpClose || !bytes.Equal(frame.Payload, closeFrame.Payload) {
			t.Fatalf("wanted: close %x\ngot: opcode %d %x", closeFrame.Payload, frame.Opcode, frame.Payload)
		}
	})

	t.Run("should keep a held server message when its origin closes after a close frame", func(t *testing.T) {
		// An origin failing the connection sends its close frame and then closes the TCP
		// connection (RFC 6455 7.1.7). It started closing rather than vanished, so the
		// message it sent before the close still reaches the client, then the close.
		closeFrame := marasiws.Frame{Fin: true, Opcode: marasiws.OpClose, Payload: []byte{0x03, 0xea}}
		harness := newWebSocketCheckpointHarnessFrames(t, []marasiws.Frame{
			{Fin: true, Opcode: marasiws.OpText, Payload: []byte("echo")},
			closeFrame,
		}, nil)
		holdServerMessages(t, harness)
		client, buffered := harness.open(t)
		defer client.Close()
		origin := receiveOriginConnection(t, harness)

		held := receiveHeldWebSocketMessage(t, harness.held)
		assertHeldPayload(t, held, "echo")
		origin.Close()
		select {
		case item := <-harness.abandoned:
			t.Fatalf("a held message was abandoned when its origin closed after a close frame: %s", item.ID)
		case <-time.After(200 * time.Millisecond):
		}
		if err := harness.proxy.ForwardCheckpoint(held.ID, CheckpointForward{}); err != nil {
			t.Fatalf("forwarding: %v", err)
		}
		heldClose := receiveHeldWebSocketMessage(t, harness.held)
		if err := harness.proxy.ForwardCheckpoint(heldClose.ID, CheckpointForward{}); err != nil {
			t.Fatalf("forwarding the close frame: %v", err)
		}

		if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatalf("setting client read deadline: %v", err)
		}
		var got []string
		for {
			frame, err := marasiws.ReadFrame(buffered.Reader)
			if err != nil {
				t.Fatalf("reading after %q: %v", got, err)
			}
			got = append(got, fmt.Sprintf("%d %x", frame.Opcode, frame.Payload))
			if frame.Opcode == marasiws.OpClose {
				break
			}
		}
		want := []string{fmt.Sprintf("%d %x", marasiws.OpText, "echo"), fmt.Sprintf("%d %x", marasiws.OpClose, closeFrame.Payload)}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("wanted: %q\ngot: %q", want, got)
		}
	})

	t.Run("should let a forward that resolved the message first stand", func(t *testing.T) {
		// The forward lands before the origin closes, so the close finds nothing to abandon.
		harness := newWebSocketCheckpointHarness(t, []byte("forwarded"), func(harness *webSocketCheckpointHarness, message domain.WebSocketMessage) {
			if err := harness.proxy.ForwardCheckpoint(message.ID, CheckpointForward{}); err != nil {
				t.Errorf("forwarding: %v", err)
			}
			(<-harness.originConns).Close()
		})
		holdServerMessages(t, harness)
		client, buffered := harness.open(t)
		defer client.Close()

		held := receiveHeldWebSocketMessage(t, harness.held)
		if texts := clientTextFrames(t, client, buffered); len(texts) != 1 || texts[0] != "forwarded" {
			t.Fatalf("wanted: %q\ngot: %q", []string{"forwarded"}, texts)
		}
		select {
		case message := <-harness.messages:
			if message.ID != held.ID || message.Metadata["dropped"] == true {
				t.Fatalf("\nwanted:\n%s forwarded\ngot:\n%s dropped=%v", held.ID, message.ID, message.Metadata["dropped"])
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the forwarded message record")
		}
		select {
		case item := <-harness.abandoned:
			t.Fatalf("a forwarded message was abandoned: %s", item.ID)
		case <-time.After(200 * time.Millisecond):
		}
	})
}

// consecutiveMessageFrames returns two messages and then "after". Fragmented messages
// are split into two frames each.
func consecutiveMessageFrames(fragmented bool) []marasiws.Frame {
	message := func(first, rest string) []marasiws.Frame {
		if !fragmented {
			return []marasiws.Frame{{Fin: true, Opcode: marasiws.OpText, Payload: []byte(first + rest)}}
		}
		return []marasiws.Frame{
			{Fin: false, Opcode: marasiws.OpText, Payload: []byte(first)},
			{Fin: true, Opcode: marasiws.OpContinuation, Payload: []byte(rest)},
		}
	}
	frames := message("first ", "message")
	frames = append(frames, message("second ", "message")...)
	return append(frames, marasiws.Frame{Fin: true, Opcode: marasiws.OpText, Payload: []byte("after")})
}

// readTextMessages reassembles n text messages from frames, failing on a timeout.
func readTextMessages(t *testing.T, n int, next func() (marasiws.Frame, error)) []string {
	t.Helper()
	var messages []string
	var current []byte
	for len(messages) < n {
		frame, err := next()
		if err != nil {
			t.Fatalf("reading frame after %q: %v", messages, err)
		}
		if frame.Opcode != marasiws.OpText && frame.Opcode != marasiws.OpContinuation {
			continue
		}
		current = append(current, frame.Payload...)
		if frame.Fin {
			messages = append(messages, string(current))
			current = nil
		}
	}
	return messages
}

func assertHeldPayload(t *testing.T, held domain.WebSocketMessage, want string) {
	t.Helper()
	if string(held.Payload) != want {
		t.Fatalf("wanted held: %q\ngot: %q", want, held.Payload)
	}
}

func TestProxy_CheckpointWebSocketConsecutiveHolds(t *testing.T) {
	t.Parallel()

	edited := []byte("edited")
	for _, fragmented := range []bool{true, false} {
		name := "single-frame"
		if fragmented {
			name = "fragmented"
		}

		t.Run("should hold the next server message after a forward when the origin sent both and idles ("+name+")", func(t *testing.T) {
			harness := newWebSocketCheckpointHarnessFrames(t, consecutiveMessageFrames(fragmented), nil)
			holdServerMessages(t, harness)
			client, buffered := harness.open(t)
			defer client.Close()

			first := receiveHeldWebSocketMessage(t, harness.held)
			assertHeldPayload(t, first, "first message")
			if err := harness.proxy.ForwardCheckpoint(first.ID, CheckpointForward{Payload: &edited}); err != nil {
				t.Fatalf("forwarding: %v", err)
			}
			second := receiveHeldWebSocketMessage(t, harness.held)
			assertHeldPayload(t, second, "second message")
			if err := harness.proxy.DropCheckpoint(second.ID); err != nil {
				t.Fatalf("dropping: %v", err)
			}
			after := receiveHeldWebSocketMessage(t, harness.held)
			assertHeldPayload(t, after, "after")
			if err := harness.proxy.ForwardCheckpoint(after.ID, CheckpointForward{}); err != nil {
				t.Fatalf("forwarding: %v", err)
			}

			if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatalf("setting client read deadline: %v", err)
			}
			got := readTextMessages(t, 2, func() (marasiws.Frame, error) { return marasiws.ReadFrame(buffered.Reader) })
			if got[0] != "edited" || got[1] != "after" {
				t.Fatalf("wanted: %q\ngot: %q", []string{"edited", "after"}, got)
			}
		})

		t.Run("should hold the next client message after a forward when the client sent both and idles ("+name+")", func(t *testing.T) {
			harness := newWebSocketCheckpointHarness(t, nil, nil)
			harness.proxy.SetWebSocketIntercept(true)
			client, buffered := harness.open(t)
			defer client.Close()
			for _, frame := range consecutiveMessageFrames(fragmented) {
				if err := marasiws.WriteFrame(buffered, frame, true); err != nil {
					t.Fatalf("writing frame: %v", err)
				}
			}
			if err := buffered.Flush(); err != nil {
				t.Fatalf("flushing frames: %v", err)
			}

			first := receiveHeldWebSocketMessage(t, harness.held)
			assertHeldPayload(t, first, "first message")
			if err := harness.proxy.ForwardCheckpoint(first.ID, CheckpointForward{Payload: &edited}); err != nil {
				t.Fatalf("forwarding: %v", err)
			}
			second := receiveHeldWebSocketMessage(t, harness.held)
			assertHeldPayload(t, second, "second message")
			if err := harness.proxy.DropCheckpoint(second.ID); err != nil {
				t.Fatalf("dropping: %v", err)
			}
			after := receiveHeldWebSocketMessage(t, harness.held)
			assertHeldPayload(t, after, "after")
			if err := harness.proxy.ForwardCheckpoint(after.ID, CheckpointForward{}); err != nil {
				t.Fatalf("forwarding: %v", err)
			}

			got := readTextMessages(t, 2, func() (marasiws.Frame, error) {
				select {
				case frame := <-harness.originFrames:
					return frame, nil
				case <-time.After(5 * time.Second):
					return marasiws.Frame{}, errors.New("timed out waiting for an origin frame")
				}
			})
			if got[0] != "edited" || got[1] != "after" {
				t.Fatalf("wanted: %q\ngot: %q", []string{"edited", "after"}, got)
			}
		})
	}
}

type websocketRepositoryStub struct {
	connection *domain.WebSocketConnection
	messages   []*domain.WebSocketMessage
}

type recordingWebSocketRepository struct {
	websocketRepositoryStub
	updates chan *domain.WebSocketConnection
}

func (r *websocketRepositoryStub) InsertConnection(*domain.WebSocketConnection) error { return nil }
func (r *websocketRepositoryStub) UpdateConnection(*domain.WebSocketConnection) error { return nil }
func (r *websocketRepositoryStub) GetConnection(uuid.UUID) (*domain.WebSocketConnection, error) {
	return r.connection, nil
}
func (r *websocketRepositoryStub) GetConnectionByRequestID(uuid.UUID) (*domain.WebSocketConnection, error) {
	return r.connection, nil
}
func (r *websocketRepositoryStub) ListConnections(*uuid.UUID, int) ([]*domain.WebSocketConnection, *uuid.UUID, error) {
	return nil, nil, nil
}
func (r *websocketRepositoryStub) ListMessages(uuid.UUID, *uuid.UUID, int) ([]*domain.WebSocketMessage, *uuid.UUID, error) {
	return nil, nil, nil
}
func (r *websocketRepositoryStub) QueryMessages(uuid.UUID, domain.WebSocketMessageQuery) (domain.WebSocketMessagePage, error) {
	return domain.WebSocketMessagePage{}, nil
}
func (r *websocketRepositoryStub) QueryMessagesContext(context.Context, uuid.UUID, domain.WebSocketMessageQuery) (domain.WebSocketMessagePage, error) {
	return domain.WebSocketMessagePage{}, nil
}
func (r *websocketRepositoryStub) InsertMessage(*domain.WebSocketMessage) error { return nil }
func (r *websocketRepositoryStub) GetMessage(uuid.UUID) (*domain.WebSocketMessage, error) {
	if len(r.messages) == 0 {
		return nil, nil
	}
	return r.messages[0], nil
}
func (r *websocketRepositoryStub) GetMessages(uuid.UUID) ([]*domain.WebSocketMessage, error) {
	return r.messages, nil
}
func (r *websocketRepositoryStub) CountMessages(uuid.UUID) (int, error) {
	return len(r.messages), nil
}
func (r *websocketRepositoryStub) GetMessagesByRequestID(uuid.UUID) ([]*domain.WebSocketMessage, error) {
	return r.messages, nil
}

func (r *recordingWebSocketRepository) UpdateConnection(connection *domain.WebSocketConnection) error {
	if r.updates != nil {
		r.updates <- connection
	}
	return nil
}

func (r *sessionTestErrorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func receiveSessionDBWrite(t *testing.T, writes <-chan any) any {
	t.Helper()

	select {
	case item := <-writes:
		return item
	case <-time.After(5 * time.Second):
		t.Fatalf("\nwanted DB write:\n%v\ngot:\n%v", "queued", "timeout")
		return nil
	}
}

func TestProxy_RunWebSocketSession(t *testing.T) {
	t.Parallel()

	t.Run("clean lifecycle", func(t *testing.T) {
		connectionID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating connection UUID: %v", err)
		}
		requestID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating request UUID: %v", err)
		}

		clientConnection, clientPeer := net.Pipe()
		upstreamConnection, upstreamPeer := net.Pipe()
		defer clientPeer.Close()
		defer upstreamPeer.Close()

		deadline := time.Now().Add(5 * time.Second)
		if deadlineErr := clientPeer.SetDeadline(deadline); deadlineErr != nil {
			t.Fatalf("setting client peer deadline: %v", deadlineErr)
		}
		if deadlineErr := upstreamPeer.SetDeadline(deadline); deadlineErr != nil {
			t.Fatalf("setting upstream peer deadline: %v", deadlineErr)
		}

		openEvents := make(chan domain.WebSocketConnection, 2)
		closeEvents := make(chan domain.WebSocketConnection, 2)
		proxy := &Proxy{
			WebSocketRegistry: marasiws.NewRegistry(),
			DBWriteChannel:    make(chan any, 2),
			OnWebSocketOpen: func(connection domain.WebSocketConnection) error {
				openEvents <- connection
				return nil
			},
			OnWebSocketClose: func(connection domain.WebSocketConnection) error {
				closeEvents <- connection
				return nil
			},
		}
		connection := marasiws.NewConnection(
			connectionID,
			requestID,
			clientConnection,
			clientConnection,
			upstreamConnection,
			nil,
		)
		record := domain.WebSocketConnection{
			ID:        connectionID,
			RequestID: requestID,
			Transport: "ws",
			Host:      "marasi.app",
			Path:      "/socket",
		}
		runResult := make(chan error, 1)
		released := make(chan struct{})
		go func() {
			runResult <- proxy.runWebSocketSessionWithRelease(connection, record, func() { close(released) })
		}()
		select {
		case <-released:
			if _, exists := proxy.WebSocketRegistry.Get(connectionID); !exists {
				t.Fatal("\nwanted:\nWebSocket registered before HTTP admission release\ngot:\nrelease before registration")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for HTTP admission release")
		}

		openItem := receiveSessionDBWrite(t, proxy.DBWriteChannel)
		openRecord, ok := openItem.(*domain.WebSocketConnection)
		if !ok {
			t.Fatalf("\nwanted DB write type:\n%T\ngot:\n%T", (*domain.WebSocketConnection)(nil), openItem)
		}
		if openRecord.ID != connectionID {
			t.Fatalf("\nwanted connection ID:\n%s\ngot:\n%s", connectionID, openRecord.ID)
		}
		if openRecord.RequestID != requestID {
			t.Fatalf("\nwanted request ID:\n%s\ngot:\n%s", requestID, openRecord.RequestID)
		}
		if openRecord.State != "open" {
			t.Fatalf("\nwanted state:\n%q\ngot:\n%q", "open", openRecord.State)
		}
		if openRecord.StartedAt.IsZero() {
			t.Fatalf("\nwanted StartedAt:\n%v\ngot:\n%v", "initialized", openRecord.StartedAt)
		}
		if openRecord.ClosedAt != nil {
			t.Fatalf("\nwanted ClosedAt:\n%v\ngot:\n%v", nil, openRecord.ClosedAt)
		}
		select {
		case event := <-openEvents:
			if event.ID != connectionID {
				t.Fatalf("\nwanted open event connection ID:\n%s\ngot:\n%s", connectionID, event.ID)
			}
			if event.State != "open" {
				t.Fatalf("\nwanted open event state:\n%q\ngot:\n%q", "open", event.State)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for websocket open event")
		}
		select {
		case event := <-openEvents:
			t.Fatalf("\nwanted websocket open event count:\n%d\ngot extra event:\n%v", 1, event)
		default:
		}

		registered, exists := proxy.WebSocketRegistry.Get(connectionID)
		if !exists {
			t.Fatalf("\nwanted registered connection exists:\n%v\ngot:\n%v", true, exists)
		}
		if registered != connection {
			t.Fatalf("\nwanted registered connection:\n%p\ngot:\n%p", connection, registered)
		}

		closePayload, err := marasiws.EncodeClosePayload(1000, "Goodbye")
		if err != nil {
			t.Fatalf("EncodeClosePayload() returned unexpected error: %v", err)
		}
		if writeErr := marasiws.WriteFrame(clientPeer, marasiws.Frame{
			Fin:     true,
			Opcode:  marasiws.OpClose,
			Payload: closePayload,
		}, true); writeErr != nil {
			t.Fatalf("writing client close frame: %v", writeErr)
		}
		if _, readErr := marasiws.ReadFrame(upstreamPeer); readErr != nil {
			t.Fatalf("reading upstream close frame: %v", readErr)
		}
		// The upstream ends the close handshake by dropping TCP.
		_ = upstreamPeer.Close()

		select {
		case sessionErr := <-runResult:
			if sessionErr != nil {
				t.Fatalf("runWebSocketSession() returned unexpected error: %v", sessionErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("\nwanted session state:\n%q\ngot:\n%q", "returned", "blocked")
		}

		updateItem := receiveSessionDBWrite(t, proxy.DBWriteChannel)
		update, ok := updateItem.(*domain.WebSocketConnectionUpdate)
		if !ok {
			t.Fatalf("\nwanted DB write type:\n%T\ngot:\n%T", (*domain.WebSocketConnectionUpdate)(nil), updateItem)
		}
		if update.Connection.State != "closed" {
			t.Fatalf("\nwanted state:\n%q\ngot:\n%q", "closed", update.Connection.State)
		}
		if update.Connection.ClosedAt == nil {
			t.Fatalf("\nwanted ClosedAt:\n%v\ngot:\n%v", "initialized", update.Connection.ClosedAt)
		}
		if update.Connection.CloseCode != 1000 {
			t.Fatalf("\nwanted close code:\n%d\ngot:\n%d", 1000, update.Connection.CloseCode)
		}
		if update.Connection.CloseReason != "Goodbye" {
			t.Fatalf("\nwanted close reason:\n%q\ngot:\n%q", "Goodbye", update.Connection.CloseReason)
		}
		select {
		case event := <-closeEvents:
			if event.ID != connectionID {
				t.Fatalf("\nwanted close event connection ID:\n%s\ngot:\n%s", connectionID, event.ID)
			}
			if event.State != "closed" {
				t.Fatalf("\nwanted close event state:\n%q\ngot:\n%q", "closed", event.State)
			}
			if event.CloseCode != 1000 {
				t.Fatalf("\nwanted close event code:\n%d\ngot:\n%d", 1000, event.CloseCode)
			}
			if event.CloseReason != "Goodbye" {
				t.Fatalf("\nwanted close event reason:\n%q\ngot:\n%q", "Goodbye", event.CloseReason)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for websocket close event")
		}
		select {
		case event := <-closeEvents:
			t.Fatalf("\nwanted websocket close event count:\n%d\ngot extra event:\n%v", 1, event)
		default:
		}
		if _, exists := proxy.WebSocketRegistry.Get(connectionID); exists {
			t.Fatalf("\nwanted registered connection exists:\n%v\ngot:\n%v", false, exists)
		}
	})

	t.Run("error lifecycle", func(t *testing.T) {
		connectionID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating connection UUID: %v", err)
		}
		requestID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating request UUID: %v", err)
		}
		readErr := errors.New("client read failed")

		clientConnection, clientPeer := net.Pipe()
		upstreamConnection, upstreamPeer := net.Pipe()
		defer clientPeer.Close()
		defer upstreamPeer.Close()

		proxy := &Proxy{
			WebSocketRegistry: marasiws.NewRegistry(),
			DBWriteChannel:    make(chan any, 2),
		}
		connection := marasiws.NewConnection(
			connectionID,
			requestID,
			&sessionTestErrorReader{err: readErr},
			clientConnection,
			upstreamConnection,
			nil,
		)
		record := domain.WebSocketConnection{
			ID:        connectionID,
			RequestID: requestID,
		}

		runResult := make(chan error, 1)
		go func() {
			runResult <- proxy.runWebSocketSession(connection, record)
		}()

		openItem := receiveSessionDBWrite(t, proxy.DBWriteChannel)
		if _, ok := openItem.(*domain.WebSocketConnection); !ok {
			t.Fatalf("\nwanted DB write type:\n%T\ngot:\n%T", (*domain.WebSocketConnection)(nil), openItem)
		}

		select {
		case sessionErr := <-runResult:
			if !errors.Is(sessionErr, readErr) {
				t.Fatalf("\nwanted wrapped error:\n%v\ngot:\n%v", readErr, sessionErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("\nwanted session state:\n%q\ngot:\n%q", "returned", "blocked")
		}

		updateItem := receiveSessionDBWrite(t, proxy.DBWriteChannel)
		update, ok := updateItem.(*domain.WebSocketConnectionUpdate)
		if !ok {
			t.Fatalf("\nwanted DB write type:\n%T\ngot:\n%T", (*domain.WebSocketConnectionUpdate)(nil), updateItem)
		}
		if update.Connection.State != "error" {
			t.Fatalf("\nwanted state:\n%q\ngot:\n%q", "error", update.Connection.State)
		}
		if update.Connection.ClosedAt == nil {
			t.Fatalf("\nwanted ClosedAt:\n%v\ngot:\n%v", "initialized", update.Connection.ClosedAt)
		}
		if update.Connection.CloseCode != 1006 {
			t.Fatalf("\nwanted close code:\n%d\ngot:\n%d", 1006, update.Connection.CloseCode)
		}
		if _, exists := proxy.WebSocketRegistry.Get(connectionID); exists {
			t.Fatalf("\nwanted registered connection exists:\n%v\ngot:\n%v", false, exists)
		}
	})

	t.Run("connection ID mismatch", func(t *testing.T) {
		connectionID := uuid.New()
		requestID := uuid.New()
		stream := &sessionTestReadWriteCloser{}
		proxy := &Proxy{
			WebSocketRegistry: marasiws.NewRegistry(),
			DBWriteChannel:    make(chan any, 2),
		}
		connection := marasiws.NewConnection(
			connectionID,
			requestID,
			stream,
			stream,
			stream,
			nil,
		)

		err := proxy.runWebSocketSession(connection, domain.WebSocketConnection{
			ID:        uuid.New(),
			RequestID: requestID,
		})
		if err == nil {
			t.Fatalf("\nwanted error containing:\n%q\ngot:\n%v", "connection ID mismatch", err)
		}
		if !strings.Contains(err.Error(), "connection ID mismatch") {
			t.Fatalf("\nwanted error containing:\n%q\ngot:\n%q", "connection ID mismatch", err)
		}
		if got := len(proxy.DBWriteChannel); got != 0 {
			t.Fatalf("\nwanted DB write count:\n%d\ngot:\n%d", 0, got)
		}
		if _, exists := proxy.WebSocketRegistry.Get(connectionID); exists {
			t.Fatalf("\nwanted registered connection exists:\n%v\ngot:\n%v", false, exists)
		}
	})

	t.Run("request ID mismatch", func(t *testing.T) {
		connectionID := uuid.New()
		requestID := uuid.New()
		stream := &sessionTestReadWriteCloser{}
		proxy := &Proxy{
			WebSocketRegistry: marasiws.NewRegistry(),
			DBWriteChannel:    make(chan any, 2),
		}
		connection := marasiws.NewConnection(
			connectionID,
			requestID,
			stream,
			stream,
			stream,
			nil,
		)

		err := proxy.runWebSocketSession(connection, domain.WebSocketConnection{
			ID:        connectionID,
			RequestID: uuid.New(),
		})
		if err == nil {
			t.Fatalf("\nwanted error containing:\n%q\ngot:\n%v", "request ID mismatch", err)
		}
		if !strings.Contains(err.Error(), "request ID mismatch") {
			t.Fatalf("\nwanted error containing:\n%q\ngot:\n%q", "request ID mismatch", err)
		}
		if got := len(proxy.DBWriteChannel); got != 0 {
			t.Fatalf("\nwanted DB write count:\n%d\ngot:\n%d", 0, got)
		}
		if _, exists := proxy.WebSocketRegistry.Get(connectionID); exists {
			t.Fatalf("\nwanted registered connection exists:\n%v\ngot:\n%v", false, exists)
		}
	})
}

func TestProxy_CloseClosesWebSockets(t *testing.T) {
	t.Parallel()

	client := &sessionTestReadWriteCloser{}
	upstream := &sessionTestReadWriteCloser{}
	connection := marasiws.NewConnection(
		uuid.New(),
		uuid.New(),
		client,
		client,
		upstream,
		nil,
	)
	registry := marasiws.NewRegistry()
	if err := registry.Add(connection); err != nil {
		t.Fatalf("Add() returned unexpected error: %v", err)
	}

	proxy, err := New()
	if err != nil {
		t.Fatal(err)
	}
	proxy.WebSocketRegistry = registry
	proxy.Close()

	if _, exists := registry.Get(connection.ID); exists {
		t.Fatalf("wanted websocket connection to be closed")
	}
	frame, err := marasiws.ReadFrame(bytes.NewReader(client.Bytes()))
	if err != nil {
		t.Fatalf("reading close frame: %v", err)
	}
	code, reason, err := marasiws.ParseClosePayload(frame.Payload)
	if err != nil {
		t.Fatalf("parsing close payload: %v", err)
	}
	if code != marasiws.CloseNormalClosure {
		t.Fatalf("wanted close code:\n%d\ngot:\n%d", marasiws.CloseNormalClosure, code)
	}
	if reason != "" {
		t.Fatalf("wanted close reason:\n%q\ngot:\n%q", "", reason)
	}
}

func TestProxy_CloseReturnsDatabaseError(t *testing.T) {
	t.Parallel()

	want := errors.New("database close failed")
	proxy, err := New()
	if err != nil {
		t.Fatal(err)
	}
	proxy.DBCloser = &errorCloser{err: want}

	err = proxy.Close()
	if !errors.Is(err, want) {
		t.Fatalf("wanted database close error:\n%v\ngot:\n%v", want, err)
	}
}

func TestProxy_CloseStopsServeCleanly(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("creating listener: %v", err)
	}

	proxy, err := New()
	if err != nil {
		t.Fatal(err)
	}
	serveResult := make(chan error, 1)
	go func() {
		serveResult <- proxy.Serve(listener)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		proxy.listenerMu.Lock()
		serving := proxy.activeListener == listener
		proxy.listenerMu.Unlock()
		if serving {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("proxy did not start serving")
		}
		time.Sleep(time.Millisecond)
	}

	proxy.Close()
	select {
	case err := <-serveResult:
		if err != nil {
			t.Fatalf("Serve() returned unexpected error during shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve() did not stop during shutdown")
	}
	close(proxy.DBWriteChannel)
}

// A Serve that registers its listener only after Close ran, as one started
// on its own goroutine just before Close can, must not serve on.
func TestProxy_ServeAfterCloseReturns(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("creating listener: %v", err)
	}
	proxy, err := New()
	if err != nil {
		t.Fatal(err)
	}
	proxy.Close()

	serveResult := make(chan error, 1)
	go func() { serveResult <- proxy.Serve(listener) }()
	select {
	case err := <-serveResult:
		if err != nil {
			t.Fatalf("Serve() after Close\nwanted:\nnil\ngot:\n%v", err)
		}
	case <-time.After(5 * time.Second):
		listener.Close()
		t.Fatal("Serve() after Close\nwanted:\nto return\ngot:\nstill serving")
	}
	if _, err := listener.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("the listener after Serve returned\nwanted:\n%v\ngot:\n%v", net.ErrClosed, err)
	}
}

func TestProxy_ActiveListenerAddress(t *testing.T) {
	t.Parallel()

	t.Run("should report no address before serving", func(t *testing.T) {
		proxy := &Proxy{}

		address, active := proxy.ActiveListenerAddress()

		if active || address != "" {
			t.Fatalf("\nwanted:\nno active listener\ngot:\n%q, %t", address, active)
		}
	})

	t.Run("should report the active listener's assigned address", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("creating listener: %v", err)
		}
		proxy, err := New()
		if err != nil {
			t.Fatal(err)
		}
		proxy.Addr, proxy.Port = "wrong-address", "1"
		serveResult := make(chan error, 1)
		go func() { serveResult <- proxy.Serve(listener) }()

		deadline := time.Now().Add(5 * time.Second)
		for {
			address, active := proxy.ActiveListenerAddress()
			if active {
				if address != listener.Addr().String() {
					t.Fatalf("\nwanted:\n%s\ngot:\n%s", listener.Addr(), address)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("proxy did not start serving")
			}
			time.Sleep(time.Millisecond)
		}

		if err := proxy.Close(); err != nil {
			t.Fatalf("closing proxy: %v", err)
		}
		if err := <-serveResult; err != nil {
			t.Fatalf("serving proxy: %v", err)
		}
		close(proxy.DBWriteChannel)

		address, active := proxy.ActiveListenerAddress()
		if active || address != "" {
			t.Fatalf("\nwanted:\nno active listener after close\ngot:\n%q, %t", address, active)
		}
	})
}

func TestProxy_GetListenerAcceptsNetListenAddresses(t *testing.T) {
	t.Parallel()

	addresses := []string{"localhost", "127.0.0.1", "0.0.0.0"}
	if probe, err := net.Listen("tcp", net.JoinHostPort("::1", "0")); err == nil {
		probe.Close()
		addresses = append(addresses, "::1")
	}

	for _, address := range addresses {
		t.Run("should bind "+address, func(t *testing.T) {
			proxy, err := New()
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			listener, err := proxy.GetListener(address, "0")
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			defer listener.Close()
		})
	}
}

func TestProxy_CloseWebSocketsClosesActiveSession(t *testing.T) {
	t.Parallel()

	clientConnection, clientPeer := net.Pipe()
	upstreamConnection, upstreamPeer := net.Pipe()
	t.Cleanup(func() {
		clientConnection.Close()
		clientPeer.Close()
		upstreamConnection.Close()
		upstreamPeer.Close()
	})
	if err := clientPeer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting client peer deadline: %v", err)
	}
	if err := upstreamPeer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting upstream peer deadline: %v", err)
	}

	proxy := &Proxy{
		WebSocketRegistry: marasiws.NewRegistry(),
		DBWriteChannel:    make(chan any, 4),
	}
	connection := marasiws.NewConnection(
		uuid.New(),
		uuid.New(),
		clientConnection,
		clientConnection,
		upstreamConnection,
		func(message *marasiws.Message) error {
			snapshot := message.ToDomain()
			proxy.DBWriteChannel <- &snapshot
			return nil
		},
	)
	runResult := make(chan error, 1)
	go func() {
		runResult <- proxy.runWebSocketSession(connection, domain.WebSocketConnection{
			ID:        connection.ID,
			RequestID: connection.RequestID,
		})
	}()

	openItem := receiveSessionDBWrite(t, proxy.DBWriteChannel)
	if _, ok := openItem.(*domain.WebSocketConnection); !ok {
		t.Fatalf("wanted websocket open write, got %T", openItem)
	}

	type frameResult struct {
		frame marasiws.Frame
		err   error
	}
	clientFrame := make(chan frameResult, 1)
	go func() {
		frame, err := marasiws.ReadFrame(clientPeer)
		clientFrame <- frameResult{frame: frame, err: err}
	}()
	upstreamFrame := make(chan frameResult, 1)
	go func() {
		frame, err := marasiws.ReadFrame(upstreamPeer)
		if err == nil {
			err = marasiws.WriteFrame(upstreamPeer, frame, false)
		}
		upstreamFrame <- frameResult{frame: frame, err: err}
	}()

	if err := proxy.CloseWebSockets(marasiws.CloseGoingAway, "listener stopped"); err != nil {
		t.Fatalf("CloseWebSockets() returned unexpected error: %v", err)
	}
	select {
	case err := <-runResult:
		if err != nil {
			t.Fatalf("runWebSocketSession() returned unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("active websocket session did not stop")
	}

	closes := map[string]*domain.WebSocketMessage{}
	var sawUpdate bool
	for len(closes) < 2 || !sawUpdate {
		item := receiveSessionDBWrite(t, proxy.DBWriteChannel)
		switch item := item.(type) {
		case *domain.WebSocketMessage:
			if item.Opcode != marasiws.OpClose {
				t.Fatalf("\nwanted close opcode:\n%d\ngot:\n%d", marasiws.OpClose, item.Opcode)
			}
			code, reason, err := marasiws.ParseClosePayload(item.Payload)
			if err != nil {
				t.Fatalf("parsing persisted close payload: %v", err)
			}
			if code != marasiws.CloseGoingAway || reason != "listener stopped" {
				t.Fatalf("\nwanted close details:\n%d %q\ngot:\n%d %q", marasiws.CloseGoingAway, "listener stopped", code, reason)
			}
			generated, _ := item.Metadata["generated"].(bool)
			if generated != (item.Direction == marasiws.DirectionFromClient) {
				t.Fatalf(
					"\nwanted generated metadata:\n%v\ngot:\n%v",
					item.Direction == marasiws.DirectionFromClient,
					item.Metadata["generated"],
				)
			}
			if _, exists := closes[item.Direction]; exists {
				t.Fatalf("duplicate websocket close direction %q", item.Direction)
			}
			if item.Direction != marasiws.DirectionFromClient && item.Direction != marasiws.DirectionFromServer {
				t.Fatalf("unexpected websocket close direction %q", item.Direction)
			}
			closes[item.Direction] = item
		case *domain.WebSocketConnectionUpdate:
			if sawUpdate {
				t.Fatalf("duplicate websocket connection update")
			}
			sawUpdate = true
		default:
			t.Fatalf("wanted websocket close message or connection update, got %T", item)
		}
	}

	for name, resultChannel := range map[string]<-chan frameResult{
		"client":   clientFrame,
		"upstream": upstreamFrame,
	} {
		select {
		case result := <-resultChannel:
			if result.err != nil {
				t.Fatalf("reading %s close frame: %v", name, result.err)
			}
			if result.frame.Opcode != marasiws.OpClose {
				t.Fatalf("wanted %s close opcode:\n%d\ngot:\n%d", name, marasiws.OpClose, result.frame.Opcode)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out reading %s close frame", name)
		}
	}

	if _, exists := proxy.WebSocketRegistry.Get(connection.ID); exists {
		t.Fatalf("wanted websocket connection to be unregistered")
	}
}

func TestProxy_CloseWebSocketDuringOpenCompletesCloseHandshake(t *testing.T) {
	t.Parallel()

	clientConnection, clientPeer := net.Pipe()
	upstreamConnection, upstreamPeer := net.Pipe()
	t.Cleanup(func() {
		clientConnection.Close()
		clientPeer.Close()
		upstreamConnection.Close()
		upstreamPeer.Close()
	})
	deadline := time.Now().Add(5 * time.Second)
	if err := clientPeer.SetDeadline(deadline); err != nil {
		t.Fatalf("setting client peer deadline: %v", err)
	}
	if err := upstreamPeer.SetDeadline(deadline); err != nil {
		t.Fatalf("setting upstream peer deadline: %v", err)
	}

	opened := make(chan struct{})
	closeReturned := make(chan struct{})
	proxy := &Proxy{
		WebSocketRegistry: marasiws.NewRegistry(),
		DBWriteChannel:    make(chan any, 4),
		OnWebSocketOpen: func(domain.WebSocketConnection) error {
			close(opened)
			<-closeReturned
			return nil
		},
	}
	connection := marasiws.NewConnection(
		uuid.New(),
		uuid.New(),
		clientConnection,
		clientConnection,
		upstreamConnection,
		func(message *marasiws.Message) error {
			snapshot := message.ToDomain()
			proxy.DBWriteChannel <- &snapshot
			return nil
		},
	)
	runResult := make(chan error, 1)
	go func() {
		runResult <- proxy.runWebSocketSession(connection, domain.WebSocketConnection{
			ID:        connection.ID,
			RequestID: connection.RequestID,
		})
	}()

	openItem := receiveSessionDBWrite(t, proxy.DBWriteChannel)
	if _, ok := openItem.(*domain.WebSocketConnection); !ok {
		t.Fatalf("wanted websocket open write, got %T", openItem)
	}
	<-opened

	clientErr := make(chan error, 1)
	go func() {
		_, err := marasiws.ReadFrame(clientPeer)
		clientErr <- err
	}()
	upstreamErr := make(chan error, 1)
	go func() {
		frame, err := marasiws.ReadFrame(upstreamPeer)
		if err == nil {
			err = marasiws.WriteFrame(upstreamPeer, frame, false)
		}
		upstreamErr <- err
	}()

	// Close while runWebSocketSession is still in OnWebSocketOpen, before the
	// relay goroutines have started: the close must not tear the sockets down
	// before the relay can read the upstream's echoed close frame.
	if err := proxy.CloseWebSocket(connection.RequestID, marasiws.CloseGoingAway, "listener stopped"); err != nil {
		close(closeReturned)
		t.Fatalf("CloseWebSocket() returned unexpected error: %v", err)
	}
	close(closeReturned)

	select {
	case err := <-runResult:
		if err != nil {
			t.Fatalf("runWebSocketSession() returned unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("active websocket session did not stop")
	}

	if err := <-clientErr; err != nil {
		t.Fatalf("reading client close frame: %v", err)
	}
	if err := <-upstreamErr; err != nil {
		t.Fatalf("echoing upstream close frame: %v", err)
	}

	closes := map[string]*domain.WebSocketMessage{}
	var sawUpdate bool
	for len(closes) < 2 || !sawUpdate {
		item := receiveSessionDBWrite(t, proxy.DBWriteChannel)
		switch item := item.(type) {
		case *domain.WebSocketMessage:
			closes[item.Direction] = item
		case *domain.WebSocketConnectionUpdate:
			sawUpdate = true
		default:
			t.Fatalf("unexpected DB write %T", item)
		}
	}
}

func TestProxy_ProjectSwitchDoesNotWriteWebSocketUpdateToNewRepository(t *testing.T) {
	t.Parallel()

	clientConnection, clientPeer := net.Pipe()
	upstreamConnection, upstreamPeer := net.Pipe()
	t.Cleanup(func() {
		clientConnection.Close()
		clientPeer.Close()
		upstreamConnection.Close()
		upstreamPeer.Close()
	})
	if err := clientPeer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting client peer deadline: %v", err)
	}
	if err := upstreamPeer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting upstream peer deadline: %v", err)
	}
	clientFrame := make(chan error, 1)
	go func() {
		_, err := marasiws.ReadFrame(clientPeer)
		clientFrame <- err
	}()
	upstreamFrame := make(chan error, 1)
	go func() {
		_, err := marasiws.ReadFrame(upstreamPeer)
		upstreamFrame <- err
	}()

	oldRepository := &recordingWebSocketRepository{
		updates: make(chan *domain.WebSocketConnection, 1),
	}
	newRepository := &recordingWebSocketRepository{
		updates: make(chan *domain.WebSocketConnection, 1),
	}
	opened := make(chan struct{})
	proxy := &Proxy{
		WebSocketRegistry: marasiws.NewRegistry(),
		DBWriteChannel:    make(chan any, 4),
		WebSocketRepo:     oldRepository,
		OnWebSocketOpen: func(domain.WebSocketConnection) error {
			close(opened)
			return nil
		},
	}
	proxy.dbWriterStarted.Store(true)
	writerDone := make(chan struct{})
	go func() {
		proxy.WriteToDB()
		close(writerDone)
	}()
	connection := marasiws.NewConnection(
		uuid.New(),
		uuid.New(),
		clientConnection,
		clientConnection,
		upstreamConnection,
		nil,
	)
	runResult := make(chan error, 1)
	go func() {
		runResult <- proxy.runWebSocketSession(connection, domain.WebSocketConnection{
			ID:        connection.ID,
			RequestID: connection.RequestID,
		})
	}()

	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("websocket session did not open")
	}

	if err := proxy.CloseWebSocketsAndFlush(); err != nil {
		t.Fatalf("CloseWebSockets() returned unexpected error: %v", err)
	}
	select {
	case update := <-oldRepository.updates:
		if update.ID != connection.ID {
			t.Fatalf("wanted old websocket update for %s, got %s", connection.ID, update.ID)
		}
	default:
		t.Fatal("old websocket update was not written to the old repository")
	}
	proxy.WebSocketRepo = newRepository

	close(proxy.DBWriteChannel)
	select {
	case <-writerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("database writer did not finish")
	}
	select {
	case <-runResult:
	case <-time.After(5 * time.Second):
		t.Fatal("websocket session did not finish after project switch")
	}

	select {
	case update := <-newRepository.updates:
		t.Fatalf("old websocket update was written to the new repository: %v", update)
	default:
	}

	for name, result := range map[string]<-chan error{
		"client":   clientFrame,
		"upstream": upstreamFrame,
	} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatalf("reading %s close frame: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out reading %s close frame", name)
		}
	}
}

func TestProxy_WebSocketControlAPIs(t *testing.T) {
	t.Parallel()

	newLiveConnection := func(t *testing.T, process marasiws.ProcessFunc) (*Proxy, *marasiws.Connection, net.Conn, net.Conn) {
		t.Helper()

		connectionID := uuid.New()
		requestID := uuid.New()
		clientConnection, clientPeer := net.Pipe()
		upstreamConnection, upstreamPeer := net.Pipe()
		t.Cleanup(func() {
			clientConnection.Close()
			clientPeer.Close()
			upstreamConnection.Close()
			upstreamPeer.Close()
		})

		connection := marasiws.NewConnection(
			connectionID,
			requestID,
			clientConnection,
			clientConnection,
			upstreamConnection,
			process,
		)
		record := &domain.WebSocketConnection{
			ID:        connectionID,
			RequestID: requestID,
			State:     "open",
			Transport: "ws",
			Host:      "marasi.app",
			Path:      "/socket",
		}
		proxy := &Proxy{
			WebSocketRegistry: marasiws.NewRegistry(),
			WebSocketRepo: &websocketRepositoryStub{
				connection: record,
				messages: []*domain.WebSocketMessage{
					{ID: uuid.New(), ConnectionID: connectionID},
				},
			},
		}
		if err := proxy.WebSocketRegistry.Add(connection); err != nil {
			t.Fatalf("registering websocket connection: %v", err)
		}

		return proxy, connection, clientPeer, upstreamPeer
	}

	t.Run("get connection and message history by request ID", func(t *testing.T) {
		proxy, connection, _, _ := newLiveConnection(t, nil)

		record, exists := proxy.GetWebSocketConnection(connection.RequestID)
		if !exists {
			t.Fatalf("wanted live connection exists: true\ngot: false")
		}
		if record.ID != connection.ID {
			t.Fatalf("wanted: %s\ngot: %s", connection.ID, record.ID)
		}
		if record.Host != "marasi.app" {
			t.Fatalf("wanted: %q\ngot: %q", "marasi.app", record.Host)
		}

		messages, err := proxy.GetWebSocketMessages(connection.RequestID)
		if err != nil {
			t.Fatalf("getting websocket messages: %v", err)
		}
		if len(messages) != 1 {
			t.Fatalf("wanted: %d\ngot: %d", 1, len(messages))
		}
		if messages[0].ConnectionID != connection.ID {
			t.Fatalf("wanted: %s\ngot: %s", connection.ID, messages[0].ConnectionID)
		}
	})

	t.Run("inject message from client to upstream", func(t *testing.T) {
		var processed *domain.WebSocketMessage
		proxy, connection, _, upstreamPeer := newLiveConnection(t, func(message *marasiws.Message) error {
			if message.RequestID == uuid.Nil {
				t.Fatalf("wanted request ID to be set on injected message")
			}
			snapshot := message.ToDomain()
			processed = &snapshot
			return nil
		})
		result := make(chan error, 1)
		go func() {
			_, err := proxy.InjectWebSocketMessage(
				connection.RequestID,
				marasiws.DirectionFromClient,
				marasiws.OpText,
				[]byte("to upstream"),
				marasiws.InjectOptions{},
			)
			result <- err
		}()

		frame, err := marasiws.ReadFrame(upstreamPeer)
		if err != nil {
			t.Fatalf("reading injected upstream frame: %v", err)
		}
		if !frame.Masked {
			t.Fatalf("wanted masked: true\ngot: false")
		}
		if string(frame.Payload) != "to upstream" {
			t.Fatalf("wanted: %q\ngot: %q", "to upstream", frame.Payload)
		}
		if err := <-result; err != nil {
			t.Fatalf("injecting upstream message: %v", err)
		}
		if processed == nil {
			t.Fatalf("wanted processed injected message")
		}
		if processed.Metadata["injected"] != true {
			t.Fatalf("wanted injected metadata: true\ngot: %v", processed.Metadata["injected"])
		}
		if processed.ConnectionID != connection.ID {
			t.Fatalf("wanted connection ID: %s\ngot: %s", connection.ID, processed.ConnectionID)
		}
	})

	t.Run("inject message from server to client", func(t *testing.T) {
		proxy, connection, clientPeer, _ := newLiveConnection(t, nil)
		result := make(chan error, 1)
		go func() {
			_, err := proxy.InjectWebSocketMessage(
				connection.RequestID,
				marasiws.DirectionFromServer,
				marasiws.OpBinary,
				[]byte("to client"),
				marasiws.InjectOptions{},
			)
			result <- err
		}()

		frame, err := marasiws.ReadFrame(clientPeer)
		if err != nil {
			t.Fatalf("reading injected client frame: %v", err)
		}
		if frame.Masked {
			t.Fatalf("wanted masked: false\ngot: true")
		}
		if string(frame.Payload) != "to client" {
			t.Fatalf("wanted: %q\ngot: %q", "to client", frame.Payload)
		}
		if err := <-result; err != nil {
			t.Fatalf("injecting client message: %v", err)
		}
	})

	t.Run("close sends normal close frame to both peers", func(t *testing.T) {
		proxy, connection, clientPeer, upstreamPeer := newLiveConnection(t, nil)
		result := make(chan error, 1)
		go func() {
			result <- proxy.CloseWebSocket(connection.RequestID, 0, "Goodbye")
		}()

		clientFrame, err := marasiws.ReadFrame(clientPeer)
		if err != nil {
			t.Fatalf("reading client close frame: %v", err)
		}
		upstreamFrame, err := marasiws.ReadFrame(upstreamPeer)
		if err != nil {
			t.Fatalf("reading upstream close frame: %v", err)
		}
		if clientFrame.Opcode != marasiws.OpClose || upstreamFrame.Opcode != marasiws.OpClose {
			t.Fatalf("wanted close opcodes: %d\ngot: %d and %d", marasiws.OpClose, clientFrame.Opcode, upstreamFrame.Opcode)
		}
		code, reason, err := marasiws.ParseClosePayload(clientFrame.Payload)
		if err != nil {
			t.Fatalf("parsing close payload: %v", err)
		}
		if code != 1000 || reason != "Goodbye" {
			t.Fatalf("wanted: %d %q\ngot: %d %q", 1000, "Goodbye", code, reason)
		}
		if err := <-result; err != nil {
			t.Fatalf("closing websocket: %v", err)
		}
	})

	t.Run("missing connection and repository return errors", func(t *testing.T) {
		proxy := &Proxy{WebSocketRegistry: marasiws.NewRegistry()}
		requestID := uuid.New()

		if _, exists := proxy.GetWebSocketConnection(requestID); exists {
			t.Fatalf("wanted live connection exists: false\ngot: true")
		}
		if _, err := proxy.InjectWebSocketMessage(requestID, marasiws.DirectionFromClient, marasiws.OpText, nil, marasiws.InjectOptions{}); !errors.Is(err, ErrWebSocketConnectionNotFound) {
			t.Fatalf("wanted: %v\ngot: %v", ErrWebSocketConnectionNotFound, err)
		}
		if err := proxy.CloseWebSocket(requestID, 1000, ""); !errors.Is(err, ErrWebSocketConnectionNotFound) {
			t.Fatalf("wanted: %v\ngot: %v", ErrWebSocketConnectionNotFound, err)
		}
		if _, err := proxy.GetWebSocketMessages(requestID); !errors.Is(err, ErrWebSocketRepositoryNotSet) {
			t.Fatalf("wanted: %v\ngot: %v", ErrWebSocketRepositoryNotSet, err)
		}
	})

	t.Run("invalid injection direction returns an error", func(t *testing.T) {
		proxy, connection, _, _ := newLiveConnection(t, nil)

		_, err := proxy.InjectWebSocketMessage(connection.RequestID, "invalid", marasiws.OpText, nil, marasiws.InjectOptions{})
		if !errors.Is(err, ErrWebSocketDirection) {
			t.Fatalf("wanted: %v\ngot: %v", ErrWebSocketDirection, err)
		}
	})
}

func TestProxy_WebSocketIntegration(t *testing.T) {
	t.Parallel()

	t.Run("ws", func(t *testing.T) {
		testProxyWebSocketIntegration(t, false, false, false, false, false)
	})
	t.Run("wss", func(t *testing.T) {
		testProxyWebSocketIntegration(t, true, false, false, false, false)
	})
	t.Run("ws interception", func(t *testing.T) {
		testProxyWebSocketIntegration(t, false, true, true, false, false)
	})
	t.Run("ws interception without handler", func(t *testing.T) {
		testProxyWebSocketIntegration(t, false, true, false, false, false)
	})
	t.Run("ws checkpoint interception", func(t *testing.T) {
		testProxyWebSocketIntegration(t, false, false, true, true, false)
	})
	t.Run("should pass frames with disabled checkpoint and global interception on", func(t *testing.T) {
		testProxyWebSocketIntegration(t, false, true, true, true, true)
	})
}

func testProxyWebSocketIntegration(
	t *testing.T,
	secure bool,
	intercept bool,
	interceptHandler bool,
	checkpointIntercept bool,
	checkpointDisabled bool,
) {
	t.Helper()

	originErrors := make(chan error, 1)
	originHandler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			originErrors <- fmt.Errorf("response writer does not support hijacking")
			return
		}

		connection, buffered, hijackErr := hijacker.Hijack()
		if hijackErr != nil {
			originErrors <- fmt.Errorf("hijacking origin connection: %w", hijackErr)
			return
		}
		defer connection.Close()

		key := req.Header.Get("Sec-WebSocket-Key")
		accept := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		if _, writeErr := fmt.Fprintf(
			buffered,
			"HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n\r\n",
			base64.StdEncoding.EncodeToString(accept[:]),
		); writeErr != nil {
			originErrors <- fmt.Errorf("writing origin handshake: %w", writeErr)
			return
		}
		if flushErr := buffered.Flush(); flushErr != nil {
			originErrors <- fmt.Errorf("flushing origin handshake: %w", flushErr)
			return
		}

		for {
			frame, readErr := marasiws.ReadFrame(buffered)
			if readErr != nil {
				return
			}

			if frame.Opcode == marasiws.OpClose {
				return
			}

			if writeErr := marasiws.WriteFrame(buffered, frame, false); writeErr != nil {
				originErrors <- fmt.Errorf("echoing origin frame: %w", writeErr)
				return
			}
			if flushErr := buffered.Flush(); flushErr != nil {
				originErrors <- fmt.Errorf("flushing origin frame: %w", flushErr)
				return
			}
		}
	})
	var origin *httptest.Server
	if secure {
		origin = httptest.NewTLSServer(originHandler)
	} else {
		origin = httptest.NewServer(originHandler)
	}
	defer origin.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dbConnection, dbErr := db.New(":memory:", logger)
	if dbErr != nil {
		t.Fatalf("creating in-memory database: %v", dbErr)
	}
	repository := db.NewProxyRepo(dbConnection)
	defaultExtensions, extensionsErr := repository.GetExtensions()
	if extensionsErr != nil {
		repository.Close()
		t.Fatalf("getting default extensions: %v", extensionsErr)
	}
	if checkpointIntercept {
		for _, extension := range defaultExtensions {
			if extension.Name != "checkpoint" {
				continue
			}
			extension.LuaContent = `
				function interceptWebSocketMessage(message)
					return message:opcode() == 1
				end
			`
			if checkpointDisabled {
				extension.Enabled = false
			}
		}
	}

	requestIDs := make(chan uuid.UUID, 1)
	messageEvents := make(chan domain.WebSocketMessage, 4)
	interceptionEvents := make(chan domain.WebSocketMessage, 4)
	proxyOptions := []func(*Proxy) error{
		WithConfigDir(t.TempDir()),
		WithDefaultRepositories(repository),
	}
	if secure {
		proxyOptions = append(proxyOptions, WithTLS())
	}
	proxyOptions = append(proxyOptions,
		WithExtensions(defaultExtensions),
		WithRequestHandler(func(req domain.ProxyRequest) error {
			requestIDs <- req.ID
			return nil
		}),
		WithResponseHandler(func(domain.ProxyResponse) error { return nil }),
		WithLogHandler(func(domain.Log) error { return nil }),
		WithWebSocketMessageHandler(func(message domain.WebSocketMessage) error {
			messageEvents <- message
			return nil
		}),
		WithBasePipeline(),
		WithDefaultModifierPipeline(),
	)
	var proxy *Proxy
	if interceptHandler {
		proxyOptions = append(proxyOptions, WithWebSocketInterceptHandler(func(message domain.WebSocketMessage) error {
			interceptionEvents <- message
			return proxy.ResolveWebSocketInterception(message.ID, marasiws.InterceptionDecision{
				Resume:  true,
				Opcode:  message.Opcode,
				Payload: message.Payload,
			})
		}))
	}
	proxy, proxyErr := New(proxyOptions...)
	if proxyErr != nil {
		repository.Close()
		t.Fatalf("creating proxy: %v", proxyErr)
	}
	proxy.SetWebSocketIntercept(intercept)
	if intercept && !interceptHandler {
		stopForward := make(chan struct{})
		defer close(stopForward)
		go func() {
			for {
				select {
				case <-stopForward:
					return
				default:
					for _, message := range proxy.GetPendingWebSocketInterceptions() {
						_ = proxy.ForwardCheckpoint(message.ID, CheckpointForward{})
					}
					time.Sleep(time.Millisecond)
				}
			}
		}()
	}

	proxyListener, listenerErr := proxy.GetListener("127.0.0.1", "0")
	if listenerErr != nil {
		proxy.Close()
		t.Fatalf("creating proxy listener: %v", listenerErr)
	}
	serveResult := make(chan error, 1)
	if secure {
		proxy.dialer.Store(newDirectDialer(nil, true))
		go proxy.WriteToDB()
		go func() {
			serveResult <- proxy.engine.serve(proxyListener)
		}()
	} else {
		go func() {
			serveResult <- proxy.Serve(proxyListener)
		}()
	}
	defer func() {
		proxyListener.Close()
		proxy.Close()
		select {
		case <-serveResult:
		case <-time.After(5 * time.Second):
		}
	}()

	proxyAddress := net.JoinHostPort(proxy.Addr, proxy.Port)
	client, dialErr := net.Dial("tcp", proxyAddress)
	if dialErr != nil {
		t.Fatalf("dialing proxy: %v", dialErr)
	}
	defer client.Close()
	if deadlineErr := client.SetDeadline(time.Now().Add(10 * time.Second)); deadlineErr != nil {
		t.Fatalf("setting client deadline: %v", deadlineErr)
	}

	originAddress := strings.TrimPrefix(strings.TrimPrefix(origin.URL, "http://"), "https://")
	requestTarget := origin.URL + "/socket"
	clientConnection := net.Conn(client)
	if secure {
		_, originPort, splitErr := net.SplitHostPort(originAddress)
		if splitErr != nil {
			t.Fatalf("splitting origin address: %v", splitErr)
		}
		originAddress = net.JoinHostPort("localhost", originPort)
		connectBuffer := bufio.NewReadWriter(bufio.NewReader(client), bufio.NewWriter(client))
		if _, writeErr := fmt.Fprintf(
			connectBuffer,
			"CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n",
			originAddress,
			originAddress,
		); writeErr != nil {
			t.Fatalf("writing CONNECT request: %v", writeErr)
		}
		if flushErr := connectBuffer.Flush(); flushErr != nil {
			t.Fatalf("flushing CONNECT request: %v", flushErr)
		}
		connectResponse, responseErr := http.ReadResponse(connectBuffer.Reader, &http.Request{Method: http.MethodConnect})
		if responseErr != nil {
			t.Fatalf("reading CONNECT response: %v", responseErr)
		}
		if connectResponse.StatusCode != http.StatusOK {
			t.Fatalf("wanted: %d\ngot: %d", http.StatusOK, connectResponse.StatusCode)
		}

		rootCAs := x509.NewCertPool()
		rootCAs.AddCert(proxy.Cert)
		tlsClient := tls.Client(client, &tls.Config{
			RootCAs:    rootCAs,
			ServerName: "localhost",
		})
		if handshakeErr := tlsClient.Handshake(); handshakeErr != nil {
			t.Fatalf("performing TLS handshake with proxy: %v", handshakeErr)
		}
		clientConnection = tlsClient
		requestTarget = "/socket"
	}

	clientBuffer := bufio.NewReadWriter(bufio.NewReader(clientConnection), bufio.NewWriter(clientConnection))
	if _, writeErr := fmt.Fprintf(
		clientBuffer,
		"GET %s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n",
		requestTarget,
		originAddress,
	); writeErr != nil {
		t.Fatalf("writing upgrade request: %v", writeErr)
	}
	if flushErr := clientBuffer.Flush(); flushErr != nil {
		t.Fatalf("flushing upgrade request: %v", flushErr)
	}

	statusLine, statusErr := clientBuffer.ReadString('\n')
	if statusErr != nil {
		t.Fatalf("reading upgrade status: %v", statusErr)
	}
	if statusLine != "HTTP/1.1 101 Switching Protocols\r\n" {
		t.Fatalf("wanted: %q\ngot: %q", "HTTP/1.1 101 Switching Protocols\r\n", statusLine)
	}
	for {
		headerLine, headerErr := clientBuffer.ReadString('\n')
		if headerErr != nil {
			t.Fatalf("reading upgrade header: %v", headerErr)
		}
		if headerLine == "\r\n" {
			break
		}
	}

	textFrame := marasiws.Frame{
		Fin:     true,
		Opcode:  marasiws.OpText,
		Payload: []byte("Hello from Marasi"),
	}
	if writeErr := marasiws.WriteFrame(clientBuffer, textFrame, true); writeErr != nil {
		t.Fatalf("writing text frame: %v", writeErr)
	}
	if flushErr := clientBuffer.Flush(); flushErr != nil {
		t.Fatalf("flushing text frame: %v", flushErr)
	}

	echo, echoErr := marasiws.ReadFrame(clientBuffer)
	if echoErr != nil {
		t.Fatalf("reading echoed frame: %v", echoErr)
	}
	if echo.Opcode != marasiws.OpText {
		t.Fatalf("wanted: %d\ngot: %d", marasiws.OpText, echo.Opcode)
	}
	if string(echo.Payload) != "Hello from Marasi" {
		t.Fatalf("wanted: %q\ngot: %q", "Hello from Marasi", string(echo.Payload))
	}

	var requestID uuid.UUID
	select {
	case requestID = <-requestIDs:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for request ID")
	}

	wantedTransport := "ws"
	if secure {
		wantedTransport = "wss"
	}

	openDeadline := time.Now().Add(5 * time.Second)
	var openMetadata map[string]any
	for time.Now().Before(openDeadline) {
		metadata, metadataErr := repository.GetMetadata(requestID)
		if metadataErr == nil && metadata["websocket.state"] == "open" {
			openMetadata = metadata
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if openMetadata == nil {
		t.Fatalf("wanted open websocket metadata before close")
	}
	if openMetadata["protocol"] != "websocket" {
		t.Fatalf("wanted: %q\ngot: %q", "websocket", openMetadata["protocol"])
	}
	if openMetadata["websocket.transport"] != wantedTransport {
		t.Fatalf("wanted: %q\ngot: %q", wantedTransport, openMetadata["websocket.transport"])
	}

	closePayload, closePayloadErr := marasiws.EncodeClosePayload(1000, "Goodbye")
	if closePayloadErr != nil {
		t.Fatalf("encoding close payload: %v", closePayloadErr)
	}
	if writeErr := marasiws.WriteFrame(clientBuffer, marasiws.Frame{
		Fin:     true,
		Opcode:  marasiws.OpClose,
		Payload: closePayload,
	}, true); writeErr != nil {
		t.Fatalf("writing close frame: %v", writeErr)
	}
	if flushErr := clientBuffer.Flush(); flushErr != nil {
		t.Fatalf("flushing close frame: %v", flushErr)
	}

	deadline := time.Now().Add(5 * time.Second)
	var connectionRecord *domain.WebSocketConnection
	var messages []*domain.WebSocketMessage
	for time.Now().Before(deadline) {
		connectionRecord, dbErr = repository.GetConnectionByRequestID(requestID)
		if dbErr == nil && connectionRecord.State == "closed" {
			messages, dbErr = repository.GetMessagesByRequestID(requestID)
			if dbErr == nil && len(messages) >= 3 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	if connectionRecord == nil {
		t.Fatalf("wanted persisted connection\ngot: nil")
	}
	if connectionRecord.State != "closed" {
		t.Fatalf("wanted: %q\ngot: %q", "closed", connectionRecord.State)
	}
	if connectionRecord.CloseCode != 1000 {
		t.Fatalf("wanted: %d\ngot: %d", 1000, connectionRecord.CloseCode)
	}
	if connectionRecord.CloseReason != "Goodbye" {
		t.Fatalf("wanted: %q\ngot: %q", "Goodbye", connectionRecord.CloseReason)
	}
	if connectionRecord.Transport != wantedTransport {
		t.Fatalf("wanted: %q\ngot: %q", wantedTransport, connectionRecord.Transport)
	}
	if len(messages) < 3 {
		t.Fatalf("wanted at least 3 messages\ngot: %d", len(messages))
	}

	closedMetadata, closedMetadataErr := repository.GetMetadata(requestID)
	if closedMetadataErr != nil {
		t.Fatalf("getting request metadata: %v", closedMetadataErr)
	}
	if closedMetadata["protocol"] != "websocket" {
		t.Fatalf("wanted: %q\ngot: %q", "websocket", closedMetadata["protocol"])
	}
	if closedMetadata["websocket.transport"] != wantedTransport {
		t.Fatalf("wanted: %q\ngot: %q", wantedTransport, closedMetadata["websocket.transport"])
	}
	if closedMetadata["websocket.state"] != "closed" {
		t.Fatalf("wanted: %q\ngot: %q", "closed", closedMetadata["websocket.state"])
	}

	var clientText, serverText bool
	for _, message := range messages {
		if message.Opcode != marasiws.OpText || string(message.Payload) != "Hello from Marasi" {
			continue
		}
		if message.Direction == marasiws.DirectionFromClient {
			clientText = true
		}
		if message.Direction == marasiws.DirectionFromServer {
			serverText = true
		}
		if checkpointDisabled {
			if message.Metadata["intercepted"] == true {
				t.Fatal("disabled checkpoint intercepted a frame")
			}
		} else if interceptHandler && message.Metadata["intercepted"] != true {
			t.Fatalf("wanted intercepted metadata: true\ngot: %v", message.Metadata["intercepted"])
		}
	}
	if !clientText {
		t.Fatalf("wanted client text message: true\ngot: false")
	}
	if !serverText {
		t.Fatalf("wanted server text message: true\ngot: false")
	}

	var clientTextEvents, serverTextEvents int

messageEventLoop:
	for {
		select {
		case message := <-messageEvents:
			if message.Opcode != marasiws.OpText || string(message.Payload) != "Hello from Marasi" {
				continue
			}
			if message.Direction == marasiws.DirectionFromClient {
				clientTextEvents++
			}
			if message.Direction == marasiws.DirectionFromServer {
				serverTextEvents++
			}
		default:
			break messageEventLoop
		}
	}
	if clientTextEvents != 1 {
		t.Fatalf("wanted client text message event count: %d\ngot: %d", 1, clientTextEvents)
	}
	if serverTextEvents != 1 {
		t.Fatalf("wanted server text message event count: %d\ngot: %d", 1, serverTextEvents)
	}

	var clientInterceptEvents, serverInterceptEvents int

interceptionEventLoop:
	for {
		select {
		case message := <-interceptionEvents:
			if message.Opcode != marasiws.OpText || string(message.Payload) != "Hello from Marasi" {
				continue
			}
			if message.Direction == marasiws.DirectionFromClient {
				clientInterceptEvents++
			}
			if message.Direction == marasiws.DirectionFromServer {
				serverInterceptEvents++
			}
		default:
			break interceptionEventLoop
		}
	}
	if interceptHandler && !checkpointDisabled {
		if clientInterceptEvents != 1 {
			t.Fatalf("wanted client interception event count: %d\ngot: %d", 1, clientInterceptEvents)
		}
		if serverInterceptEvents != 1 {
			t.Fatalf("wanted server interception event count: %d\ngot: %d", 1, serverInterceptEvents)
		}
	} else if clientInterceptEvents != 0 || serverInterceptEvents != 0 {
		t.Fatalf("wanted interception event count: %d\ngot: %d", 0, clientInterceptEvents+serverInterceptEvents)
	}
	if pending := proxy.GetPendingWebSocketInterceptions(); len(pending) != 0 {
		t.Fatalf("wanted pending interception count: %d\ngot: %d", 0, len(pending))
	}

	select {
	case originErr := <-originErrors:
		t.Fatalf("origin server returned an error: %v", originErr)
	default:
	}
}

type launchpadTestBody struct {
	closed chan struct{}
	once   sync.Once
}

func (b *launchpadTestBody) Read([]byte) (int, error) {
	<-b.closed
	return 0, io.EOF
}

func (b *launchpadTestBody) Close() error {
	b.once.Do(func() {
		close(b.closed)
	})
	return nil
}

func TestProxy_HoldLaunchpadWebSocket(t *testing.T) {
	t.Parallel()

	t.Run("hold drains and tracks body until close", func(t *testing.T) {
		proxy := &Proxy{
			launchpadWS: make(map[io.Closer]struct{}),
		}
		body := &launchpadTestBody{closed: make(chan struct{})}

		proxy.holdLaunchpadWebSocket(body)

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			proxy.launchpadWSMu.Lock()
			count := len(proxy.launchpadWS)
			proxy.launchpadWSMu.Unlock()
			if count == 1 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		proxy.launchpadWSMu.Lock()
		count := len(proxy.launchpadWS)
		proxy.launchpadWSMu.Unlock()
		if count != 1 {
			t.Fatalf("wanted held body count: %d\ngot: %d", 1, count)
		}

		proxy.closeLaunchpadWebSockets()

		select {
		case <-body.closed:
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for held body close")
		}

		deadline = time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			proxy.launchpadWSMu.Lock()
			count = len(proxy.launchpadWS)
			proxy.launchpadWSMu.Unlock()
			if count == 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		proxy.launchpadWSMu.Lock()
		count = len(proxy.launchpadWS)
		proxy.launchpadWSMu.Unlock()
		if count != 0 {
			t.Fatalf("wanted held body count: %d\ngot: %d", 0, count)
		}
	})

	t.Run("nil body is ignored", func(t *testing.T) {
		proxy := &Proxy{
			launchpadWS: make(map[io.Closer]struct{}),
		}
		proxy.holdLaunchpadWebSocket(nil)
		if len(proxy.launchpadWS) != 0 {
			t.Fatalf("wanted held body count: %d\ngot: %d", 0, len(proxy.launchpadWS))
		}
	})
}

func TestProxy_LaunchWebSocket(t *testing.T) {
	t.Parallel()

	originErrors := make(chan error, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			originErrors <- fmt.Errorf("response writer does not support hijacking")
			return
		}

		connection, buffered, hijackErr := hijacker.Hijack()
		if hijackErr != nil {
			originErrors <- fmt.Errorf("hijacking origin connection: %w", hijackErr)
			return
		}
		defer connection.Close()

		key := req.Header.Get("Sec-WebSocket-Key")
		accept := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		if _, writeErr := fmt.Fprintf(
			buffered,
			"HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n\r\n",
			base64.StdEncoding.EncodeToString(accept[:]),
		); writeErr != nil {
			originErrors <- fmt.Errorf("writing origin handshake: %w", writeErr)
			return
		}
		if flushErr := buffered.Flush(); flushErr != nil {
			originErrors <- fmt.Errorf("flushing origin handshake: %w", flushErr)
			return
		}

		for {
			frame, readErr := marasiws.ReadFrame(buffered)
			if readErr != nil {
				return
			}
			if frame.Opcode == marasiws.OpClose {
				_ = marasiws.WriteFrame(buffered, frame, false)
				_ = buffered.Flush()
				return
			}
			if writeErr := marasiws.WriteFrame(buffered, frame, false); writeErr != nil {
				originErrors <- fmt.Errorf("echoing origin frame: %w", writeErr)
				return
			}
			if flushErr := buffered.Flush(); flushErr != nil {
				originErrors <- fmt.Errorf("flushing origin frame: %w", flushErr)
				return
			}
		}
	}))
	defer origin.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dbConnection, dbErr := db.New(":memory:", logger)
	if dbErr != nil {
		t.Fatalf("creating in-memory database: %v", dbErr)
	}
	repository := db.NewProxyRepo(dbConnection)
	defaultExtensions, extensionsErr := repository.GetExtensions()
	if extensionsErr != nil {
		repository.Close()
		t.Fatalf("getting default extensions: %v", extensionsErr)
	}

	launchpadID, launchpadErr := repository.CreateLaunchpad("websocket", "launch websocket")
	if launchpadErr != nil {
		repository.Close()
		t.Fatalf("creating launchpad: %v", launchpadErr)
	}

	requestIDs := make(chan uuid.UUID, 1)
	proxy, proxyErr := New(
		WithConfigDir(t.TempDir()),
		WithDefaultRepositories(repository),
		WithExtensions(defaultExtensions),
		WithRequestHandler(func(req domain.ProxyRequest) error {
			requestIDs <- req.ID
			return nil
		}),
		WithResponseHandler(func(domain.ProxyResponse) error { return nil }),
		WithLogHandler(func(domain.Log) error { return nil }),
		WithBasePipeline(),
		WithDefaultModifierPipeline(),
	)
	if proxyErr != nil {
		repository.Close()
		t.Fatalf("creating proxy: %v", proxyErr)
	}

	proxyListener, listenerErr := proxy.GetListener("127.0.0.1", "0")
	if listenerErr != nil {
		proxy.Close()
		t.Fatalf("creating proxy listener: %v", listenerErr)
	}
	serveResult := make(chan error, 1)
	go func() {
		serveResult <- proxy.Serve(proxyListener)
	}()
	defer func() {
		proxyListener.Close()
		proxy.Close()
		select {
		case <-serveResult:
		case <-time.After(5 * time.Second):
		}
	}()

	originAddress := strings.TrimPrefix(origin.URL, "http://")
	raw := fmt.Sprintf(
		"GET /socket HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n",
		originAddress,
	)

	launchResult := make(chan error, 1)
	go func() {
		_, err := proxy.Launch(raw, launchpadID.String(), false)
		launchResult <- err
	}()

	select {
	case err := <-launchResult:
		if err != nil {
			t.Fatalf("Launch() returned unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for Launch")
	}

	var requestID uuid.UUID
	select {
	case requestID = <-requestIDs:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for request ID")
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, exists := proxy.GetWebSocketConnection(requestID); exists {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, exists := proxy.GetWebSocketConnection(requestID); !exists {
		t.Fatalf("wanted live websocket connection after Launch")
	}

	if _, err := proxy.InjectWebSocketMessage(
		requestID,
		marasiws.DirectionFromClient,
		marasiws.OpText,
		[]byte("launchpad"),
		marasiws.InjectOptions{},
	); err != nil {
		t.Fatalf("injecting websocket message: %v", err)
	}

	openDeadline := time.Now().Add(5 * time.Second)
	var openMetadata map[string]any
	for time.Now().Before(openDeadline) {
		metadata, metadataErr := repository.GetMetadata(requestID)
		if metadataErr == nil && metadata["websocket.state"] == "open" {
			openMetadata = metadata
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if openMetadata == nil {
		t.Fatalf("wanted open websocket metadata after Launch")
	}
	if openMetadata["protocol"] != "websocket" {
		t.Fatalf("wanted: %q\ngot: %q", "websocket", openMetadata["protocol"])
	}
	if openMetadata["websocket.transport"] != "ws" {
		t.Fatalf("wanted: %q\ngot: %q", "ws", openMetadata["websocket.transport"])
	}

	if err := proxy.CloseWebSocket(requestID, 1000, "done"); err != nil {
		t.Fatalf("closing websocket: %v", err)
	}

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, exists := proxy.GetWebSocketConnection(requestID); !exists {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, exists := proxy.GetWebSocketConnection(requestID); exists {
		t.Fatalf("wanted websocket connection removed after close")
	}

	closedMetadata, closedMetadataErr := repository.GetMetadata(requestID)
	if closedMetadataErr != nil {
		t.Fatalf("getting closed request metadata: %v", closedMetadataErr)
	}
	if closedMetadata["websocket.state"] != "closed" {
		t.Fatalf("wanted: %q\ngot: %q", "closed", closedMetadata["websocket.state"])
	}

	select {
	case originErr := <-originErrors:
		t.Fatalf("origin server returned an error: %v", originErr)
	default:
	}
}

// The project's repository is the traffic repository the writer refreshes.
var _ statisticsRefresher = (*db.Repository)(nil)

// refreshingTrafficRepository records each statistics refresh the database
// writer asks for.
type refreshingTrafficRepository struct {
	domain.TrafficRepository
	refreshed chan struct{}
}

func (repo *refreshingTrafficRepository) RefreshStatisticsIfDue() {
	repo.refreshed <- struct{}{}
}

func TestProxy_WriteToDBRefreshesStatisticsWhenIdle(t *testing.T) {
	t.Parallel()

	const idle = 100 * time.Millisecond
	start := func(t *testing.T) (*Proxy, *refreshingTrafficRepository) {
		t.Helper()
		repo := &refreshingTrafficRepository{refreshed: make(chan struct{}, 100)}
		proxy := &Proxy{
			TrafficRepo:     repo,
			DBWriteChannel:  make(chan any, 10),
			writerIdleDelay: idle,
		}
		done := make(chan struct{})
		go func() {
			proxy.WriteToDB()
			close(done)
		}()
		t.Cleanup(func() {
			close(proxy.DBWriteChannel)
			<-done
		})
		return proxy, repo
	}
	waitForRefresh := func(t *testing.T, repo *refreshingTrafficRepository) {
		t.Helper()
		select {
		case <-repo.refreshed:
		case <-time.After(20 * idle):
			t.Fatal("the idle writer never refreshed the statistics")
		}
	}
	write := func(proxy *Proxy) {
		barrier := &dbWriteBarrier{done: make(chan struct{})}
		proxy.DBWriteChannel <- barrier
		<-barrier.done
	}

	t.Run("should refresh the statistics once the writer has been idle", func(t *testing.T) {
		proxy, repo := start(t)
		write(proxy)

		waitForRefresh(t, repo)
	})

	t.Run("should not refresh the statistics while writes keep arriving", func(t *testing.T) {
		proxy, repo := start(t)
		for i := 0; i < 20; i++ {
			write(proxy)
			time.Sleep(idle / 10)
		}

		select {
		case <-repo.refreshed:
			t.Fatal("the writer refreshed the statistics between writes less than its idle delay apart")
		default:
		}
	})

	t.Run("should refresh the repository it last wrote to, not one swapped in since", func(t *testing.T) {
		proxy, written := start(t)
		write(proxy)
		// A project switch replaces the repository between the writer's
		// items; the new project's repository is first used by its next item.
		swapped := &refreshingTrafficRepository{refreshed: make(chan struct{}, 100)}
		proxy.TrafficRepo = swapped

		waitForRefresh(t, written)
		if n := len(swapped.refreshed); n != 0 {
			t.Fatalf("\nwanted:\nno refresh of a repository the writer has not written to\ngot:\n%d", n)
		}
	})

	t.Run("should refresh only once for one idle period", func(t *testing.T) {
		proxy, repo := start(t)
		write(proxy)
		waitForRefresh(t, repo)

		time.Sleep(5 * idle)

		if n := len(repo.refreshed); n != 0 {
			t.Fatalf("\nwanted:\n1 refresh for one idle period\ngot:\n%d more", n)
		}
	})
}

func TestNewProxyResponse_ContentType(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		statusCode  int
		status      string
		contentType string
		want        string
	}{
		{
			name:        "should store parsed content type for 302 redirect with charset parameter",
			statusCode:  http.StatusFound,
			status:      "302 Found",
			contentType: "text/html; charset=iso-8859-1",
			want:        "text/html",
		},
		{
			name:        "should lowercase parsed content type for 3xx redirect",
			statusCode:  http.StatusTemporaryRedirect,
			status:      "307 Temporary Redirect",
			contentType: "Application/JSON; charset=UTF-8",
			want:        "application/json",
		},
		{
			name:       "should fall back to text/plain for 301 redirect with no Content-Type header",
			statusCode: http.StatusMovedPermanently,
			status:     "301 Moved Permanently",
			want:       "text/plain",
		},
		{
			name:        "should fall back to text/plain for 3xx redirect with unparseable Content-Type header",
			statusCode:  http.StatusFound,
			status:      "302 Found",
			contentType: "text/html; =bad",
			want:        "text/plain",
		},
		{
			name:       "should fall back to text/plain for 304 response with no Content-Type header",
			statusCode: http.StatusNotModified,
			status:     "304 Not Modified",
			want:       "text/plain",
		},
		{
			name:        "should store parsed content type for 200 response",
			statusCode:  http.StatusOK,
			status:      "200 OK",
			contentType: "text/html; charset=utf-8",
			want:        "text/html",
		},
		{
			name:       "should fall back to application/octet-stream for 200 response with no Content-Type header",
			statusCode: http.StatusOK,
			status:     "200 OK",
			want:       "application/octet-stream",
		},
		{
			name:        "should fall back to application/octet-stream for 200 response with unparseable Content-Type header",
			statusCode:  http.StatusOK,
			status:      "200 OK",
			contentType: "application/json; =bad",
			want:        "application/octet-stream",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.com/resource", nil)
			res := &http.Response{
				Proto:      "HTTP/1.1",
				ProtoMajor: 1,
				ProtoMinor: 1,
				StatusCode: tc.statusCode,
				Status:     tc.status,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}
			if tc.contentType != "" {
				res.Header.Set("Content-Type", tc.contentType)
			}
			pair := &Pair{
				ID:       uuid.Must(uuid.NewV7()),
				Request:  req,
				Response: res,
				Timing: PairTiming{
					Requested: time.Now(),
					Responded: time.Now(),
				},
			}

			got, err := NewProxyResponse(pair)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			if got.ContentType != tc.want {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q", tc.want, got.ContentType)
			}
		})
	}
}
