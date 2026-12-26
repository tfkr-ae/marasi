package service

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// startTestControlAddress starts a network address on loopback that serves
// api, and returns it with its control password and bound address.
func startTestControlAddress(t *testing.T, api http.Handler) (*ControlAddress, string, string) {
	t.Helper()
	control := &ControlAddress{
		api:       api,
		password:  NewControlPassword("test password"),
		logWriter: io.Discard,
		events:    newEventBroadcaster(),
		status:    ControlListenerStatus{Status: ListenerInactive},
		conns:     map[net.Conn]*networkConn{},
	}
	address, port := "127.0.0.1", uint16(0)
	status, err := control.Start(context.Background(), ListenerSettings{Address: &address, Port: &port}, ControlAccess{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = control.Shutdown(context.Background()) })
	return control, control.Password(), *status.ControlListener
}

func TestControlAddressShutdown(t *testing.T) {
	t.Parallel()

	t.Run("should not stall on a request in flight that reads the network address's state", func(t *testing.T) {
		entered := make(chan struct{})
		var control *ControlAddress
		api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			// Let Shutdown start waiting for this request first.
			time.Sleep(100 * time.Millisecond)
			_ = control.closesConnection(r)
			w.WriteHeader(http.StatusNoContent)
		})
		control, token, address := startTestControlAddress(t, api)

		request, err := http.NewRequest(http.MethodGet, "http://"+address+"/service/status", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		responded := make(chan error, 1)
		go func() {
			response, err := http.DefaultClient.Do(request)
			if err == nil {
				response.Body.Close()
			}
			responded <- err
		}()
		<-entered

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		started := time.Now()
		err = control.Shutdown(ctx)
		if elapsed := time.Since(started); err != nil || elapsed > time.Second {
			t.Fatalf("\nwanted:\nShutdown returns nil within 1s\ngot:\n%v after %s", err, elapsed)
		}
		if err := <-responded; err != nil {
			t.Fatalf("\nwanted:\nthe request in flight answered\ngot:\n%v", err)
		}
	})
}

func TestControlAddressResumeAfterHandover(t *testing.T) {
	t.Parallel()

	t.Run("should make Shutdown wait for a request in flight when the address cannot be bound again", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var finished atomic.Bool
		api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-release
			finished.Store(true)
			w.WriteHeader(http.StatusNoContent)
		})
		control, token, address := startTestControlAddress(t, api)

		request, err := http.NewRequest(http.MethodPost, "http://"+address+"/service/restart", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		go func() {
			if response, err := http.DefaultClient.Do(request); err == nil {
				response.Body.Close()
			}
		}()
		<-entered

		if _, _, err := control.suspendForHandover(); err != nil {
			t.Fatal(err)
		}
		// Free the address the way a platform that cannot hand a socket
		// over does, so resuming has to bind it again.
		control.mu.Lock()
		if err := control.run.closeHandover(); err != nil {
			t.Fatal(err)
		}
		control.mu.Unlock()
		occupier, err := net.Listen("tcp4", address)
		if err != nil {
			t.Fatal(err)
		}
		defer occupier.Close()
		if err := control.resumeAfterHandover(context.Background()); err == nil {
			t.Fatal("\nwanted:\nresume fails on an occupied address\ngot:\nnil")
		}

		go func() {
			time.Sleep(100 * time.Millisecond)
			close(release)
		}()
		if err := control.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !finished.Load() {
			t.Fatal("\nwanted:\nShutdown returns after the request in flight finished\ngot:\nShutdown returned first")
		}
	})
}

// blockingWriter calls blocked while it writes a line that holds text.
type blockingWriter struct {
	text    string
	blocked func()
}

func (w blockingWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.text) {
		w.blocked()
	}
	return len(p), nil
}

func TestControlAddressAppliesAccessBeforeServing(t *testing.T) {
	t.Parallel()

	const oldOrigin = "http://old.example"
	// newControl is a control address that allows oldOrigin. Replacing its
	// origins with null logs a warning before they change, and the log write
	// holds that change until answered has a request's status, or a while.
	newControl := func(answered chan int) *ControlAddress {
		return &ControlAddress{
			api:      http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
			password: NewControlPassword(""),
			origins:  []string{oldOrigin},
			logWriter: blockingWriter{text: NullOriginWarning([]string{"null"}), blocked: func() {
				select {
				case status := <-answered:
					answered <- status
				case <-time.After(300 * time.Millisecond):
				}
			}},
			events: newEventBroadcaster(),
			status: ControlListenerStatus{Status: ListenerInactive},
			conns:  map[net.Conn]*networkConn{},
		}
	}
	// request sends a request from oldOrigin once address takes connections.
	request := func(address string, answered chan int) {
		r, _ := http.NewRequest(http.MethodGet, "http://"+address+"/service/status", nil)
		r.Header.Set("Origin", oldOrigin)
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if res, err := http.DefaultClient.Do(r); err == nil {
				res.Body.Close()
				answered <- res.StatusCode
				return
			}
		}
		answered <- 0
	}
	access := ControlAccess{AllowedOrigins: &[]string{"null"}}

	t.Run("should judge a request queued on a handed-over socket by the new origins", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		answered := make(chan int, 1)
		control := newControl(answered)
		t.Cleanup(func() { _ = control.Shutdown(context.Background()) })
		go request(listener.Addr().String(), answered)
		if _, err := control.StartOn(context.Background(), listener, access); err != nil {
			t.Fatal(err)
		}
		if got := <-answered; got != http.StatusForbidden {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusForbidden, got)
		}
	})

	t.Run("should judge a request on the address moved to by the new origins", func(t *testing.T) {
		answered := make(chan int, 1)
		control := newControl(answered)
		t.Cleanup(func() { _ = control.Shutdown(context.Background()) })
		address, port := "127.0.0.1", uint16(0)
		if _, err := control.Start(context.Background(), ListenerSettings{Address: &address, Port: &port}, ControlAccess{}); err != nil {
			t.Fatal(err)
		}
		free, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		target := free.Addr().String()
		port = uint16(free.Addr().(*net.TCPAddr).Port)
		free.Close()
		go request(target, answered)
		if _, err := control.Update(context.Background(), &ListenerSettings{Address: &address, Port: &port}, access); err != nil {
			t.Fatal(err)
		}
		if got := <-answered; got != http.StatusForbidden {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusForbidden, got)
		}
	})
}
