package marasi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/extensions"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

const blockingHookBody = `print("entered"); while true do end`
const blockingCheckpointBody = `while true do end`

// hookCase names one Lua hook and the modifier or helper that calls it.
type hookCase struct {
	extension string
	function  string
}

// interruptibleHook registers an OnLog callback that reports when Lua prints,
// and cleans up by cancelling ext's execution context.
func interruptibleHook(t *testing.T, ext *extensions.Runtime) <-chan struct{} {
	t.Helper()
	t.Cleanup(ext.Cancel)
	entered := make(chan struct{})
	var once sync.Once
	ext.OnLog = func(extensions.ExtensionLog) error {
		once.Do(func() { close(entered) })
		return nil
	}
	return entered
}

// interruptibleCheckpoint gives cp a cancellable execution context and reports when its predicate starts.
func interruptibleCheckpoint(t *testing.T, cp *extensions.CheckpointRuntime) <-chan struct{} {
	t.Helper()
	cp.ExecutionContext, cp.CancelExecution = context.WithCancel(context.Background())
	t.Cleanup(cp.CancelExecution)
	entered := make(chan struct{})
	var once sync.Once
	cp.OnPredicateEnter = func() {
		once.Do(func() { close(entered) })
	}
	return entered
}

// awaitEntered cancels once the hook is inside Lua, then waits for the caller to return.
func awaitEntered(t *testing.T, entered <-chan struct{}, cancel context.CancelFunc, done <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("hook did not enter Lua")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("hook was not interrupted")
	}
}

// runRequestModifier runs modifier on a pair for req, then forwards the request to its
// target unless the modifier dropped the pair, as the base pipeline does. It returns
// errHoldDropped for a drop.
func runRequestModifier(proxy *Proxy, modifier PairModifier, req *http.Request) error {
	pair := NewTestPair(req)
	err := modifier(proxy, pair)
	req = pair.Request
	if !pair.Dropped() {
		// The round trip ignores cancellation so the test sees the forwarding decision itself.
		forwarded := req.Clone(context.WithoutCancel(req.Context()))
		forwarded.RequestURI = ""
		if res, rtErr := http.DefaultTransport.RoundTrip(forwarded); rtErr == nil {
			res.Body.Close()
		}
	}
	return holdResult(pair, err)
}

func TestRequestModifiersFailClosedWhenInterrupted(t *testing.T) {
	t.Parallel()

	modifiers := []struct {
		hookCase
		modifier PairModifier
	}{
		{hookCase{"workshop", "request"}, ExtensionsRequestModifier},
		{hookCase{"checkpoint", "interceptRequest"}, CheckpointRequestModifier},
	}
	for _, tc := range modifiers {
		for _, source := range []string{"execution context", "request context"} {
			t.Run(tc.extension+" "+tc.function+" interrupted by "+source+" should not reach the origin", func(t *testing.T) {
				var hits atomic.Int32
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
				}))
				defer origin.Close()

				proxy := newTestProxy(t, testExtensions[tc.extension])
				var entered <-chan struct{}
				var cancelExec context.CancelFunc
				if tc.extension == "checkpoint" {
					updateExtension(t, proxy, tc.extension, "function "+tc.function+"(request) "+blockingCheckpointBody+" end")
					cp := proxy.CheckpointRuntime()
					entered = interruptibleCheckpoint(t, cp)
					cancelExec = cp.CancelExecution
				} else {
					updateExtension(t, proxy, tc.extension, "return { "+tc.function+" = function(request) "+blockingHookBody+" end }")
					ext, _ := proxy.GetExtension(tc.extension)
					entered = interruptibleHook(t, ext)
					cancelExec = ext.Cancel
				}

				reqCtx, cancelRequest := context.WithCancel(context.Background())
				defer cancelRequest()
				req := httptest.NewRequest(http.MethodGet, origin.URL, nil).WithContext(reqCtx)
				var err error

				cancel := cancelExec
				if source == "request context" {
					cancel = cancelRequest
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					err = runRequestModifier(proxy, tc.modifier, req)
				}()
				awaitEntered(t, entered, cancel, done)

				if got := hits.Load(); got != 0 {
					t.Fatalf("origin received %d requests after an interrupted hook", got)
				}
				if !errors.Is(err, errHoldDropped) {
					t.Fatalf("wanted: %v\ngot: %v", errHoldDropped, err)
				}
			})
		}

		t.Run(tc.extension+" "+tc.function+" Lua error should still reach the origin", func(t *testing.T) {
			var hits atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
			}))
			defer origin.Close()

			proxy := newTestProxy(t, testExtensions[tc.extension])
			if tc.extension == "checkpoint" {
				updateExtension(t, proxy, tc.extension, "function "+tc.function+`(request) error("boom") end`)
			} else {
				updateExtension(t, proxy, tc.extension, "return { "+tc.function+` = function(request) error("boom") end }`)
			}
			req := httptest.NewRequest(http.MethodGet, origin.URL, nil)

			if err := runRequestModifier(proxy, tc.modifier, req); err != nil {
				t.Fatalf("wanted: nil\ngot: %v", err)
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("wanted origin to receive 1 request\ngot: %d", got)
			}
		})
	}
}

func TestResponseModifiersFailClosedWhenInterrupted(t *testing.T) {
	t.Parallel()

	modifiers := []struct {
		hookCase
		modifier PairModifier
	}{
		{hookCase{"workshop", "response"}, ExtensionsResponseModifier},
		{hookCase{"checkpoint", "interceptResponse"}, CheckpointResponseModifier},
	}
	for _, tc := range modifiers {
		for _, source := range []string{"execution context", "request context"} {
			t.Run(tc.extension+" "+tc.function+" interrupted by "+source+" should drop the response", func(t *testing.T) {
				proxy := newTestProxy(t, testExtensions[tc.extension])
				var entered <-chan struct{}
				var cancelExec context.CancelFunc
				if tc.extension == "checkpoint" {
					updateExtension(t, proxy, tc.extension, "function "+tc.function+"(response) "+blockingCheckpointBody+" end")
					cp := proxy.CheckpointRuntime()
					entered = interruptibleCheckpoint(t, cp)
					cancelExec = cp.CancelExecution
				} else {
					updateExtension(t, proxy, tc.extension, "return { "+tc.function+" = function(response) "+blockingHookBody+" end }")
					ext, _ := proxy.GetExtension(tc.extension)
					entered = interruptibleHook(t, ext)
					cancelExec = ext.Cancel
				}

				reqCtx, cancelRequest := context.WithCancel(context.Background())
				defer cancelRequest()
				res := testResponse("held")
				res.Request = httptest.NewRequest(http.MethodGet, "https://marasi.app", nil).WithContext(reqCtx)

				cancel := cancelExec
				if source == "request context" {
					cancel = cancelRequest
				}
				var err error
				done := make(chan struct{})
				go func() {
					defer close(done)
					pair := newResponsePair(res)
					err = holdResult(pair, tc.modifier(proxy, pair))
				}()
				awaitEntered(t, entered, cancel, done)

				if !errors.Is(err, errHoldDropped) {
					t.Fatalf("wanted: %v\ngot: %v", errHoldDropped, err)
				}
			})
		}

		t.Run(tc.extension+" "+tc.function+" Lua error should still return the response", func(t *testing.T) {
			proxy := newTestProxy(t, testExtensions[tc.extension])
			if tc.extension == "checkpoint" {
				updateExtension(t, proxy, tc.extension, "function "+tc.function+`(response) error("boom") end`)
			} else {
				updateExtension(t, proxy, tc.extension, "return { "+tc.function+` = function(response) error("boom") end }`)
			}
			res := testResponse("held")
			res.Request = httptest.NewRequest(http.MethodGet, "https://marasi.app", nil)

			pair := newResponsePair(res)
			if err := holdResult(pair, tc.modifier(proxy, pair)); err != nil {
				t.Fatalf("wanted: nil\ngot: %v", err)
			}
		})
	}
}

func TestWebSocketHooksFailClosedWhenInterrupted(t *testing.T) {
	t.Parallel()

	hooks := []struct {
		hookCase
		run func(*Proxy, *marasiws.Message)
	}{
		{hookCase{"workshop", "ws_message"}, processWebSocketMessageExtensions},
		{hookCase{"checkpoint", "interceptWebSocketMessage"}, func(proxy *Proxy, message *marasiws.Message) {
			shouldInterceptWebSocketMessage(proxy, message)
		}},
	}
	for _, tc := range hooks {
		t.Run(tc.extension+" "+tc.function+" interrupted by execution context should drop the message", func(t *testing.T) {
			var proxy *Proxy
			var entered <-chan struct{}
			var cancelExec context.CancelFunc
			if tc.extension == "checkpoint" {
				proxy = newTestProxy(t, testExtensions["checkpoint"])
				updateExtension(t, proxy, "checkpoint", "function "+tc.function+"(message) "+blockingCheckpointBody+" end")
				cp := proxy.CheckpointRuntime()
				entered = interruptibleCheckpoint(t, cp)
				cancelExec = cp.CancelExecution
			} else {
				proxy = newTestProxy(t, testExtensions["workshop"])
				updateExtension(t, proxy, tc.extension, "return { "+tc.function+" = function(message) "+blockingHookBody+" end }")
				ext, _ := proxy.GetExtension(tc.extension)
				entered = interruptibleHook(t, ext)
				cancelExec = ext.Cancel
			}

			message := &marasiws.Message{}
			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.run(proxy, message)
			}()
			awaitEntered(t, entered, cancelExec, done)

			if !message.Dropped {
				t.Fatal("wanted interrupted hook to drop the message")
			}
		})

		t.Run(tc.extension+" "+tc.function+" Lua error should not drop the message", func(t *testing.T) {
			var proxy *Proxy
			if tc.extension == "checkpoint" {
				proxy = newTestProxy(t, testExtensions["checkpoint"])
				updateExtension(t, proxy, "checkpoint", "function "+tc.function+`(message) error("boom") end`)
			} else {
				proxy = newTestProxy(t, newTestPackagedExtension(t, testExtensions["workshop"].ID, "workshop",
					"return { "+tc.function+` = function(message) error("boom") end }`))
			}

			message := &marasiws.Message{}
			tc.run(proxy, message)

			if message.Dropped {
				t.Fatal("wanted script error to leave the message undropped")
			}
		})
	}
}
