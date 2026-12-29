package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// controlRetireTimeout bounds how long a closed network address waits for the
// request that closed it to write its response before cutting it off.
const controlRetireTimeout = 5 * time.Second

// errControlAddressHandedOver refuses a move or stop while a restart has
// handed the network address to a successor: the successor or a rollback
// decides where it ends up.
var errControlAddressHandedOver = errors.New("control listener network address is handed over to a restart")

// errControlAddressClosed refuses a start once the instance is stopping.
var errControlAddressClosed = errors.New("the instance is stopping")

// Update moves the network address to settings, and replaces the control
// password and the allowed origins with access. A nil settings keeps the
// address. The new address is bound before the old one closes, so a failed
// bind leaves the old one serving and the access unchanged. Moving to the
// address already bound and setting what is already held change nothing.
// A move beyond loopback with no password is refused unless access removes
// the password, the consent of --no-password.
func (c *ControlAddress) Update(ctx context.Context, settings *ListenerSettings, access ControlAccess) (ControlListenerStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.run == nil {
		return ControlListenerStatus{}, ErrListenerInactive
	}
	if c.run.suspended {
		return ControlListenerStatus{}, errControlAddressHandedOver
	}
	var moved net.Listener
	if settings != nil {
		endpoint, err := listenerEndpoint(*settings)
		if err != nil {
			return ControlListenerStatus{}, err
		}
		if endpoint != c.run.listener.Addr().String() {
			if err := c.requirePassword(endpoint, access); err != nil {
				return ControlListenerStatus{}, err
			}
			if moved, err = c.listen(ctx, endpoint); err != nil {
				return ControlListenerStatus{}, err
			}
			c.retire(ctx, c.run)
		}
	}
	// As in startRun, access applies before the new address accepts.
	changed := c.applyAccess(ctx, access)
	if moved != nil {
		c.run = c.serve(moved)
	}
	if moved != nil || access.Password.removes() {
		c.warnNoPassword(c.run)
	}
	status := c.activeStatus(c.run)
	if moved == nil && !changed {
		return status, nil
	}
	c.setStatus(status)
	c.events.publish("control_listener.updated", status)
	return status, nil
}

// Stop closes the network address and keeps no endpoint, so the next Start
// names its address. The socket and the control password are not affected.
func (c *ControlAddress) Stop(ctx context.Context) (ControlListenerStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.run == nil {
		return ControlListenerStatus{}, ErrListenerInactive
	}
	if c.run.suspended {
		return ControlListenerStatus{}, errControlAddressHandedOver
	}
	c.retire(ctx, c.run)
	c.run = nil
	c.setStatus(ControlListenerStatus{Status: ListenerInactive})
	status := c.Status()
	c.events.publish("control_listener.stopped", status)
	return status, nil
}

// retire closes run for a Stop or Update made by the request with context
// ctx. The listener and every other connection close now, which ends their
// event streams. A request that arrived on run itself keeps its connection
// until its response is written; the server then closes it.
func (c *ControlAddress) retire(ctx context.Context, run *controlAddressRun) {
	if err := run.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		fmt.Fprintf(c.logWriter, "closing control listener network address: %v\n", err)
	}
	trigger, _ := ctx.Value(networkConnKey{}).(*networkConn)
	c.connsMu.Lock()
	for _, tracked := range c.conns {
		if tracked.run == run && tracked != trigger {
			_ = tracked.conn.Close()
		}
	}
	c.connsMu.Unlock()
	c.retiring.Add(1)
	go func() {
		defer c.retiring.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), controlRetireTimeout)
		defer cancel()
		if err := run.server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, net.ErrClosed) {
			_ = run.server.Close()
		}
		<-run.served
	}()
}

// closesConnection reports whether the network address that r arrived on is
// no longer the active one, or r authenticated with a password that is no
// longer the current one, so r's connection must close after its response.
func (c *ControlAddress) closesConnection(r *http.Request) bool {
	tracked, ok := r.Context().Value(networkConnKey{}).(*networkConn)
	if !ok {
		return false
	}
	c.mu.Lock()
	retired := tracked.run != c.run
	c.mu.Unlock()
	c.connsMu.Lock()
	defer c.connsMu.Unlock()
	return retired || tracked.generation != c.password.currentGeneration()
}

// activeStatus is the status of the network address serving run.
func (c *ControlAddress) activeStatus(run *controlAddressRun) ControlListenerStatus {
	address := run.listener.Addr().String()
	return c.withAccess(ControlListenerStatus{Status: ListenerActive, ControlListener: &address})
}

// controlAccessInput is who may use the network address, in the body of
// POST /service/control-listener/start and /update.
type controlAccessInput struct {
	Password       string   `json:"password,omitempty" jsonschema:"control password to set, replacing the current one; it cannot be empty, start or end with whitespace, or hold control characters. Leave out to keep the current one"`
	NoPassword     bool     `json:"no_password,omitempty" jsonschema:"true removes the control password, and is needed to serve beyond loopback without one; only when the user chose that. false is refused, and so is giving it with password"`
	AllowedOrigins []string `json:"allowed_origins,omitempty" jsonschema:"origins that a browser page may call the address from while no password is set, such as http://localhost:5173; replaces the whole list, and an empty list allows none. Leave out to keep it"`
}

type controlStartInput struct {
	Address string `json:"address" jsonschema:"hostname or IP address on the instance machine, without a port: 127.0.0.1 for that machine only, or one from listener_interfaces"`
	Port    uint16 `json:"port" jsonschema:"TCP port; 0 picks a free one"`
	controlAccessInput
}

type controlUpdateInput struct {
	Address string `json:"address,omitempty" jsonschema:"address to move to, without a port; give port with it. Leave out both to stay"`
	Port    uint16 `json:"port,omitempty" jsonschema:"TCP port to move to; 0 picks a free one. Give address with it"`
	controlAccessInput
}

var _ = declareTool(routeTool[noInput, ControlListenerStatus](toolSpec{
	name:   "service_control_status",
	route:  "GET /service/control-listener/status",
	effect: toolReads,
	description: `Status of the control listener's network address, where agents, apps and the CLI on other machines control this instance: the address, whether a control password guards it and which browser origins it allows. ` +
		`The password itself is never shown. control_listener is null when only the local socket serves. For the proxy's address use listener_status.`,
}))

var _ = declareTool(routeTool[controlStartInput, ControlListenerStatus](toolSpec{
	name:           "service_control_start",
	route:          "POST /service/control-listener/start",
	effect:         toolDestroys, // it can replace the password and the origins
	noProjectToken: instanceOnly,
	description: `Open remote control: serve this instance's control API and MCP at a network address, so another machine or device can drive it. Whoever reaches it, with the password if one is set, controls the whole instance. ` +
		`It is plain HTTP, so beyond a trusted network it needs an SSH tunnel, a VPN or a TLS reverse proxy. ` +
		`An address beyond loopback without a password fails with password_required. Fails with listener_already_active when it runs: use service_control_update. ` +
		`Then connect a device with service_control_pair.`,
}))

// controlChangeCutsOff is what an agent on the network address must know
// before it changes that address.
const controlChangeCutsOff = `If you are connected through the network address, you get this result and are then cut off: `

var _ = declareTool(routeTool[controlUpdateInput, ControlListenerStatus](toolSpec{
	name:           "service_control_update",
	route:          "POST /service/control-listener/update",
	effect:         toolDestroys,
	noProjectToken: instanceOnly,
	description: `Change the control password, or move the control listener's network address, or replace its allowed browser origins, while it runs. Give at least one change; what you leave out stays. ` +
		`A new password closes every connection that used the old one, and a move closes every connection to the old address. ` +
		controlChangeCutsOff + `the user must put the new password or address in your MCP settings. A client on the local socket is not affected. ` +
		`Fails with listener_inactive when there is no network address: use service_control_start.`,
}))

var _ = declareTool(routeTool[noInput, ControlListenerStatus](toolSpec{
	name:           "service_control_stop",
	route:          "POST /service/control-listener/stop",
	effect:         toolDestroys,
	noProjectToken: instanceOnly,
	description: `Close remote control: stop serving this instance at its network address, and disconnect every device and agent that uses it. The instance, its proxy and the local socket keep running. ` +
		controlChangeCutsOff + `only someone on the instance machine can open it again.`,
}))

func (s *Server) serveControlListenerStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, r, http.StatusOK, s.control.Status())
}

func (s *Server) serveControlListenerStart(w http.ResponseWriter, r *http.Request) {
	settings, access, err := decodeControlListenerRequest(r, true)
	if err != nil {
		writeControlListenerError(w, r, err)
		return
	}
	status, err := s.control.Start(r.Context(), *settings, access)
	s.writeControlListenerResult(w, r, status, err)
}

func (s *Server) serveControlListenerUpdate(w http.ResponseWriter, r *http.Request) {
	settings, access, err := decodeControlListenerRequest(r, false)
	if err != nil {
		writeControlListenerError(w, r, err)
		return
	}
	status, err := s.control.Update(r.Context(), settings, access)
	s.writeControlListenerResult(w, r, status, err)
}

// decodeControlListenerRequest decodes the body of a start or update of the
// network address: address and port, plus password to set the control
// password or no_password true to remove it, and allowed_origins to replace
// the allowed origins. A field left out keeps its value. An update may leave
// out address and port to keep the address, returning nil settings, but
// must change something.
func decodeControlListenerRequest(r *http.Request, addressRequired bool) (*ListenerSettings, ControlAccess, error) {
	var access ControlAccess
	fields, err := decodeListenerFields(r)
	if err != nil {
		return nil, access, err
	}
	if raw, ok := fields["password"]; ok {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil || value == "" {
			return nil, access, errInvalidListenerRequest
		}
		if err := CheckControlPassword(value); err != nil {
			return nil, access, err
		}
		access.Password = SetPassword(value)
		delete(fields, "password")
	}
	if raw, ok := fields["no_password"]; ok {
		var remove bool
		if err := json.Unmarshal(raw, &remove); err != nil || !remove || !access.Password.keeps() {
			return nil, access, errInvalidListenerRequest
		}
		access.Password = RemovePassword()
		delete(fields, "no_password")
	}
	if raw, ok := fields["allowed_origins"]; ok {
		var origins []string
		if err := json.Unmarshal(raw, &origins); err != nil || origins == nil {
			return nil, access, errInvalidListenerRequest
		}
		checked, err := CheckAllowedOrigins(origins)
		if err != nil {
			return nil, access, err
		}
		access.AllowedOrigins = &checked
		delete(fields, "allowed_origins")
	}
	if len(fields) == 0 && !addressRequired {
		if access.Password.keeps() && access.AllowedOrigins == nil {
			return nil, access, errInvalidListenerRequest
		}
		return nil, access, nil
	}
	settings, err := listenerSettingsFrom(fields)
	if err != nil {
		return nil, access, err
	}
	return &settings, access, nil
}

func (s *Server) serveControlListenerStop(w http.ResponseWriter, r *http.Request) {
	if !emptyRequestBody(r) {
		writeControlListenerError(w, r, errInvalidListenerRequest)
		return
	}
	status, err := s.control.Stop(r.Context())
	s.writeControlListenerResult(w, r, status, err)
}

// writeControlListenerResult writes the outcome of a lifecycle change. A
// request that arrived on an address the change closed is told so with
// Connection: close, and the server closes its connection after this
// response.
func (s *Server) writeControlListenerResult(w http.ResponseWriter, r *http.Request, status ControlListenerStatus, err error) {
	if err != nil {
		writeControlListenerError(w, r, err)
		return
	}
	if s.control.closesConnection(r) {
		w.Header().Set("Connection", "close")
	}
	writeJSON(w, r, http.StatusOK, status)
}

// writeControlListenerError writes a control listener lifecycle failure
// with the error codes the proxy listener routes use, plus
// restart_in_progress. A failed bind also carries the reason, such as an
// address already in use.
func writeControlListenerError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrInvalidControlPassword) {
		writeRefusal(w, r, http.StatusBadRequest, "invalid_password", err.Error())
		return
	}
	if errors.Is(err, ErrInvalidAllowedOrigin) {
		writeRefusal(w, r, http.StatusBadRequest, "invalid_origin", err.Error())
		return
	}
	if errors.Is(err, ErrPasswordRequired) {
		writeRefusal(w, r, http.StatusBadRequest, "password_required", err.Error())
		return
	}
	if errors.Is(err, errControlAddressHandedOver) {
		writeRefusal(w, r, http.StatusConflict, "restart_in_progress", "the instance is restarting")
		return
	}
	if errors.Is(err, ErrListenerUnavailable) {
		writeRefusal(w, r, http.StatusConflict, "listener_unavailable", err.Error())
		return
	}
	writeListenerError(w, r, err)
}
