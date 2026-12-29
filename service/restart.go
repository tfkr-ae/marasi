package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"

	"github.com/tfkr-ae/marasi/domain"
)

// Successor is the instance that took over after a restart.
type Successor struct {
	Version       string  // version the successor reports
	ProxyListener *string // successor's proxy listener, nil when stopped
}

// ErrSocketHandoverRejected means the successor build does not recognize the
// flags for handed-over listener sockets, so a restart closes those sockets
// and retries by address.
var ErrSocketHandoverRejected = errors.New("successor does not support handed-over listener sockets")

// RestartError is a successor that failed or did not become ready in time.
type RestartError struct {
	Log string // log file the successor wrote to
	Err error
}

func (e *RestartError) Error() string { return e.Err.Error() }
func (e *RestartError) Unwrap() error { return e.Err }

// Handover is what a restart hands to its successor besides the instance name.
type Handover struct {
	Project         string  // project the successor opens
	ProxyListener   *string // proxy listener address, none when nil
	ControlListener *string // control listener network address, none when nil
	// ProxyListenerSocket and ControlListenerSocket are the listeners'
	// sockets, still bound, for the successor to serve from. Each is nil
	// where the platform cannot hand a socket over, and the successor binds
	// the address instead. The Server owns them.
	ProxyListenerSocket   *os.File
	ControlListenerSocket *os.File
	Password              string   // control password the successor keeps, "" for none
	AllowedOrigins        []string // origins the successor allows without a password
}

// SuccessorStart hands the instance name to a successor started from the
// installed build, with handover's project open and its listeners serving,
// and waits for it to report ready. The Server has already stopped the proxy
// listener, stopped accepting on the network address, and released the
// project. On failure SuccessorStart has taken the instance name back before
// it returns, and the error is a *RestartError.
type SuccessorStart func(ctx context.Context, handover Handover) (Successor, error)

// EnableRestart serves POST /service/restart with start (docs/adr/2026-10-18-restart-hands-over-and-rolls-back.md).
func (s *Server) EnableRestart(start SuccessorStart) {
	s.restartMu.Lock()
	s.restart = start
	s.restartMu.Unlock()
}

// heldCheckpointItem is a held Checkpoint item that a restart would drop.
type heldCheckpointItem struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Summary string `json:"summary"`
}

func heldCheckpointItems(items []domain.CheckpointItem) []heldCheckpointItem {
	held := make([]heldCheckpointItem, 0, len(items))
	for _, item := range items {
		held = append(held, heldCheckpointItem{ID: item.ID.String(), Type: item.Type, Summary: checkpointSummary(item)})
	}
	return held
}

var errInvalidRestartRequest = errors.New("invalid restart request")

// decodeRestart reads an optional {"force": bool} body.
func decodeRestart(r *http.Request) (bool, error) {
	fields, err := decodeBodyFields(r)
	if err != nil {
		return false, errInvalidRestartRequest
	}
	force := false
	for name, raw := range fields {
		if name != "force" {
			return false, errInvalidRestartRequest
		}
		if err := json.Unmarshal(raw, &force); err != nil || string(raw) == "null" {
			return false, errInvalidRestartRequest
		}
	}
	return force, nil
}

// restartInput is the body of POST /service/restart.
type restartInput struct {
	Force bool `json:"force,omitempty" jsonschema:"true drops the items held in Checkpoint; without it, held items refuse the restart"`
}

// restartResponse is the POST /service/restart response.
type restartResponse struct {
	Instance      string  `json:"instance"`
	Status        string  `json:"status" jsonschema:"restarted"`
	Version       string  `json:"version" jsonschema:"version that now runs"`
	ProxyListener *string `json:"proxy_listener"`
}

var _ = declareTool(routeTool[restartInput, restartResponse](toolSpec{
	name:           "service_restart",
	route:          "POST /service/restart",
	effect:         toolDestroys,
	noProjectToken: instanceOnly,
	description: `Restart this Marasi service instance, to run an update that update_install put in place (restart_required in service_status). ` +
		`It keeps the project, the proxy listener's address, the control listener's network address and the control password, and returns once the new process serves them. ` +
		`Read service_status again afterwards: project_token is new. Live WebSocket connections, running launches and Armory runs end. ` +
		`Fails with checkpoint_items_held while Checkpoint holds traffic: forward or drop the items it lists, or set force. ` +
		`After restart_failed the old process keeps running, and message says why.`,
}))

// serveRestart hands this instance over to a successor, or keeps it running
// on the old build when the successor fails (docs/adr/2026-10-18-restart-hands-over-and-rolls-back.md).
func (s *Server) serveRestart(w http.ResponseWriter, r *http.Request) {
	s.restartMu.Lock()
	start := s.restart
	if start == nil || s.projects == nil || s.listener == nil {
		s.restartMu.Unlock()
		writeJSON(w, r, http.StatusNotImplemented, map[string]string{"error": "restart_unavailable"})
		return
	}
	if s.restarting {
		s.restartMu.Unlock()
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "restart_in_progress"})
		return
	}
	s.restarting = true
	s.restartMu.Unlock()
	handedOver := false
	defer func() {
		if !handedOver {
			s.restartMu.Lock()
			s.restarting = false
			s.restartMu.Unlock()
		}
	}()
	// A restart never cancels or races an install, swap included: it waits
	// for none to run and keeps new ones from starting until it fails.
	if !s.installer.holdForRestart() {
		writeJSON(w, r, http.StatusConflict, updateErrorBody{Error: "update_in_progress", Message: "an update is installing on this instance; restart once it ends"})
		return
	}
	defer func() {
		if !handedOver {
			s.installer.releaseRestart()
		}
	}()

	force, err := decodeRestart(r)
	if err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_restart_request", "message": `body must be empty or {"force": true|false}`})
		return
	}
	// Without force nothing held is dropped: every drop below checks first,
	// and the last check runs once no project work is left to hold an item.
	dropHeld := func() error {
		if force {
			s.dropPendingCheckpoint()
			return nil
		}
		if held := heldCheckpointItems(s.proxy.CheckpointItems()); len(held) != 0 {
			return &heldItemsError{items: held}
		}
		return nil
	}
	if err := dropHeld(); err != nil {
		writeHeldItems(w, r, err.(*heldItemsError))
		return
	}

	// A restart finishes once begun, even if its client leaves: half a
	// handover would leave the project and listener unowned.
	ctx := context.WithoutCancel(r.Context())
	proxyListener := s.listener.Status().ProxyListener
	s.events.publish("service.restarting", struct {
		Instance      string  `json:"instance"`
		Project       string  `json:"project"`
		ProxyListener *string `json:"proxy_listener"`
	}{Instance: s.instance, Project: s.projects.Path(), ProxyListener: proxyListener})

	// The sockets are handed over, never released: no other socket on the
	// host can take a port in between, so an instance started on port 0
	// keeps the port its clients already use, and a connection that arrives
	// meanwhile waits in the backlog.
	var stepErr error
	var proxySocket *os.File
	if proxyListener != nil {
		proxySocket, stepErr = s.listener.StopForHandover(ctx)
	}
	defer closeSocket(proxySocket)
	var release projectRelease
	if stepErr == nil {
		release, stepErr = s.projects.release(ctx, dropHeld)
	}
	var controlListener *string
	var controlSocket *os.File
	if stepErr == nil && s.control != nil {
		controlListener, controlSocket, stepErr = s.control.suspendForHandover()
	}
	var successor Successor
	if stepErr == nil {
		handover := Handover{Project: release.path, ProxyListener: proxyListener, ControlListener: controlListener, ProxyListenerSocket: proxySocket, ControlListenerSocket: controlSocket}
		if s.control != nil {
			handover.Password = s.control.Password()
			handover.AllowedOrigins = s.control.AllowedOrigins()
		}
		successor, stepErr = start(ctx, handover)
		if errors.Is(stepErr, ErrSocketHandoverRejected) && (proxySocket != nil || controlSocket != nil) {
			// An older installed build predates socket handover flags; release
			// the bound duplicates so the successor can bind the addresses.
			closeSocket(proxySocket)
			proxySocket = nil
			if s.control != nil {
				if err := s.control.endHandover(); err != nil {
					fmt.Fprintln(s.control.logWriter, err)
				}
			}
			handover.ProxyListenerSocket = nil
			handover.ControlListenerSocket = nil
			successor, stepErr = start(ctx, handover)
		}
	}
	if stepErr != nil {
		s.rollBackRestart(ctx, w, r, release, proxyListener, proxySocket, stepErr)
		return
	}

	handedOver = true
	if s.control != nil {
		if err := s.control.endHandover(); err != nil {
			fmt.Fprintln(s.control.logWriter, err)
		}
	}
	release.abandon()
	s.exit()
	writeJSON(w, r, http.StatusOK, restartResponse{Instance: s.instance, Status: "restarted", Version: successor.Version, ProxyListener: successor.ProxyListener})
}

// rollBackRestart takes the project and listener back after a failed
// handover and reports the failure. The proxy listener serves again from
// proxySocket, the socket it kept bound, or binds proxyListener again where
// the platform could not hand a socket over.
func (s *Server) rollBackRestart(ctx context.Context, w http.ResponseWriter, r *http.Request, release projectRelease, proxyListener *string, proxySocket *os.File, cause error) {
	var rollbackErr error
	if release.reopen != nil {
		rollbackErr = wrapError("reopening project", release.reopen(ctx))
	}
	if proxyListener != nil && s.listener.Status().ProxyListener == nil {
		rollbackErr = errors.Join(rollbackErr, wrapError("restarting proxy listener", resumeListener(ctx, s.listener, *proxyListener, proxySocket)))
	}
	if s.control != nil {
		rollbackErr = errors.Join(rollbackErr, wrapError("taking back control listener network address", s.control.resumeAfterHandover(ctx)))
	}
	var held *heldItemsError
	if errors.As(cause, &held) {
		s.publishRestartFailed(cause.Error(), "")
		if rollbackErr != nil {
			writeJSON(w, r, http.StatusInternalServerError, updateErrorBody{Error: "restart_failed", Message: fmt.Sprintf("%v; %v", cause, rollbackErr)})
			return
		}
		writeHeldItems(w, r, held)
		return
	}
	var restartErr *RestartError
	logPath := ""
	if errors.As(cause, &restartErr) {
		logPath = restartErr.Log
	}
	message := cause.Error()
	if logPath != "" {
		message = fmt.Sprintf("%s (successor log: %s)", message, logPath)
	}
	if rollbackErr != nil {
		message = fmt.Sprintf("%s; %v", message, rollbackErr)
	}
	s.publishRestartFailed(cause.Error(), logPath)
	writeJSON(w, r, http.StatusInternalServerError, struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Log     string `json:"log,omitempty"`
	}{Error: "restart_failed", Message: message, Log: logPath})
}

func (s *Server) publishRestartFailed(message, logPath string) {
	s.events.publish("service.restart_failed", struct {
		Instance string `json:"instance"`
		Error    string `json:"error"`
		Log      string `json:"log,omitempty"`
	}{Instance: s.instance, Error: message, Log: logPath})
}

// heldItemsError refuses a restart that would drop held Checkpoint items.
type heldItemsError struct {
	items []heldCheckpointItem
}

func (e *heldItemsError) Error() string {
	return fmt.Sprintf("%d held Checkpoint items would be dropped; forward or drop them, or force the restart", len(e.items))
}

func writeHeldItems(w http.ResponseWriter, r *http.Request, held *heldItemsError) {
	writeJSON(w, r, http.StatusConflict, struct {
		Error   string               `json:"error"`
		Message string               `json:"message"`
		Items   []heldCheckpointItem `json:"items"`
	}{Error: "checkpoint_items_held", Message: held.Error(), Items: held.items})
}

func wrapError(action string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", action, err)
}

// closeSocket closes a socket kept bound for a handover, if any.
func closeSocket(socket *os.File) {
	if socket != nil {
		_ = socket.Close()
	}
}

// resumeListener starts the proxy listener from socket, or binds endpoint
// when socket is nil.
func resumeListener(ctx context.Context, listener ListenerLifecycle, endpoint string, socket *os.File) error {
	if socket == nil {
		return startListenerAt(ctx, listener, endpoint)
	}
	served, err := fileListener(socket)
	if err != nil {
		return err
	}
	_, err = listener.StartOn(ctx, served)
	return err
}

// startListenerAt starts the proxy listener on endpoint, a host:port.
func startListenerAt(ctx context.Context, listener ListenerLifecycle, endpoint string) error {
	host, portText, err := net.SplitHostPort(endpoint)
	if err != nil {
		return err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return err
	}
	value := uint16(port)
	_, err = listener.Start(ctx, ListenerSettings{Address: &host, Port: &value})
	return err
}
