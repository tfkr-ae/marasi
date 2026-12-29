package service

import (
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// launchConnectionRecord is the control API JSON shape of a launch connection.
type launchConnectionRecord struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Host string    `json:"host"`
	Port int       `json:"port"`
	TLS  bool      `json:"tls"`
	SNI  string    `json:"sni,omitempty"`
	// ALPN is the list the connection was opened with, and NegotiatedALPN what
	// the origin chose from it, "" for none. Both are absent without a list.
	ALPN           []string `json:"alpn,omitzero"`
	NegotiatedALPN *string  `json:"negotiated_alpn,omitempty"`
	Protocol       string   `json:"protocol,omitempty"`
	State          string   `json:"state"`
	Reason         string   `json:"reason,omitempty"`
	OpenedAt       string   `json:"opened_at"`
	ClosedAt       string   `json:"closed_at,omitempty"`
}

type launchConnectionList struct {
	Items []launchConnectionRecord `json:"items"`
}

// launchConnectionClosed is the 409 conflict response when closing an already
// closed launch connection, carrying its closed record next to the error code.
type launchConnectionClosed struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
	launchConnectionRecord
}

var errInvalidLaunchConnectionRequest = errors.New("invalid launch connection request")

// launchpadConnectionOpenInput is the body of POST /launch/connection.
type launchpadConnectionOpenInput struct {
	launchTargetRequest
	Protocol string `json:"protocol,omitempty" enum:"h2" jsonschema:"h2 negotiates HTTP/2 now, for normal HTTP/2 launches only; leave out for a plain TCP or TLS connection. Cannot be combined with alpn"`
	Name     string `json:"name,omitempty" jsonschema:"name to recognise the connection by; default is its id"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadConnectionOpenInput, launchConnectionRecord](toolSpec{
	name:   "launchpad_connection_open",
	route:  "POST /launch/connection",
	effect: toolChanges,
	description: `Open a launch connection: a live TCP, TLS or HTTP/2 connection to an origin that several launches reuse, for bugs that depend on one connection, such as request smuggling or connection state. ` +
		`It connects now, through waypoints and the selected upstream proxy. Then pass its id as connection_id to launchpad_launch, from any launchpad. ` +
		`It carries one launch at a time (connection_busy), never reconnects once closed (connection_closed), and closes when a launch on it is cancelled, the upstream proxy changes or another project opens. ` +
		`Without protocol it takes raw launches and normal HTTP/1.1 ones; if you gave alpn and the origin chose anything but HTTP/1.x, only raw ones. ` +
		`For hand-written HTTP/2 frames give alpn ['h2'], not protocol h2, which writes the frames itself and refuses raw launches. negotiated_alpn is what the origin chose from alpn, empty for none. Close it with launchpad_connection_close when you are done.`,
}))

// launchpadConnectionListInput is the input of launchpad_connection_list.
type launchpadConnectionListInput struct {
	optionalProjectToken
}

var _ = declareTool(routeTool[launchpadConnectionListInput, launchConnectionList](toolSpec{
	name:   "launchpad_connection_list",
	route:  "GET /launch/connection",
	effect: toolReads,
	description: `List open launch connections, the live origin connections that launches can reuse, oldest first. ` +
		`They belong to the open project and not to one launchpad. Closed ones are left out; read those with launchpad_connection_get.`,
}))

// launchpadConnectionGetInput is the path of GET /launch/connection/{id}.
type launchpadConnectionGetInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the launch connection, from launchpad_connection_open or launchpad_connection_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[launchpadConnectionGetInput, launchConnectionRecord](toolSpec{
	name:   "launchpad_connection_get",
	route:  "GET /launch/connection/{id}",
	effect: toolReads,
	description: `Read one launch connection, open or recently closed, for example to see whether the origin closed it after a launch. ` +
		`When state is closed, reason is user, origin_closed, route_swapped (the upstream proxy changed), cancelled (a launch on it was cancelled) or interrupted (a project switch or service stop).`,
}))

// launchpadConnectionCloseInput is the path of
// POST /launch/connection/{id}/close.
type launchpadConnectionCloseInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the launch connection, from launchpad_connection_open or launchpad_connection_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[launchpadConnectionCloseInput, launchConnectionRecord](toolSpec{
	name:   "launchpad_connection_close",
	route:  "POST /launch/connection/{id}/close",
	effect: toolDestroys,
	description: `Close an open launch connection. It cannot be reopened, so open another to continue. ` +
		`One that is already closed is refused with connection_closed, and the refusal holds its record.`,
}))

func addLaunchConnectionRoutes(raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy) {
	raw.HandleFunc("POST /launch/connection", func(w http.ResponseWriter, r *http.Request) {
		if !checkOpenProjectToken(projects, runID, w, r) {
			return
		}
		options, err := decodeLaunchConnectionOpen(r)
		if err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_launch_connection_request", err.Error())
			return
		}
		conn, err := proxy.OpenLaunchConnection(r.Context(), options)
		if err != nil {
			if errors.Is(err, domain.ErrInvalidLaunchTarget) || errors.Is(err, domain.ErrInvalidLaunchConnection) {
				writeRefusal(w, r, http.StatusBadRequest, "invalid_launch_connection_request", err.Error())
				return
			}
			writeRefusal(w, r, http.StatusBadGateway, "upstream_error", err.Error())
			return
		}
		writeJSON(w, r, http.StatusOK, launchConnectionRecordFromDomain(conn))
	})

	raw.HandleFunc("GET /launch/connection", func(w http.ResponseWriter, r *http.Request) {
		if !checkOpenProjectToken(projects, runID, w, r) {
			return
		}
		conns := proxy.LaunchConnections()
		items := make([]launchConnectionRecord, 0, len(conns))
		for _, conn := range conns {
			items = append(items, launchConnectionRecordFromDomain(conn))
		}
		writeJSON(w, r, http.StatusOK, launchConnectionList{Items: items})
	})

	raw.HandleFunc("GET /launch/connection/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !checkOpenProjectToken(projects, runID, w, r) {
			return
		}
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "bad_request", "launch connection id must be a UUID")
			return
		}
		conn, err := proxy.GetLaunchConnection(id)
		if errors.Is(err, domain.ErrLaunchConnectionNotFound) {
			writeRefusal(w, r, http.StatusNotFound, "not_found", err.Error())
			return
		}
		if err != nil {
			writeRefusal(w, r, http.StatusInternalServerError, "internal_server_error", err.Error())
			return
		}
		writeJSON(w, r, http.StatusOK, launchConnectionRecordFromDomain(conn))
	})

	raw.HandleFunc("POST /launch/connection/{id}/close", func(w http.ResponseWriter, r *http.Request) {
		if !checkOpenProjectToken(projects, runID, w, r) {
			return
		}
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "bad_request", "launch connection id must be a UUID")
			return
		}
		conn, err := proxy.CloseLaunchConnection(id)
		switch {
		case errors.Is(err, domain.ErrLaunchConnectionNotFound):
			writeRefusal(w, r, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, domain.ErrLaunchConnectionClosed):
			writeJSON(w, r, http.StatusConflict, launchConnectionClosed{
				Error:                  "connection_closed",
				Message:                err.Error(),
				launchConnectionRecord: launchConnectionRecordFromDomain(conn),
			})
		case err != nil:
			writeRefusal(w, r, http.StatusInternalServerError, "internal_server_error", err.Error())
		default:
			writeJSON(w, r, http.StatusOK, launchConnectionRecordFromDomain(conn))
		}
	})
}

func decodeLaunchConnectionOpen(r *http.Request) (domain.LaunchConnectionOptions, error) {
	var body struct {
		launchTargetRequest
		Protocol string `json:"protocol"`
		Name     string `json:"name"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return domain.LaunchConnectionOptions{}, errInvalidLaunchConnectionRequest
	}

	target, err := body.toDomain()
	if err != nil {
		return domain.LaunchConnectionOptions{}, err
	}
	return (domain.LaunchConnectionOptions{
		Target:   target,
		Name:     body.Name,
		Protocol: domain.LaunchConnectionProtocol(body.Protocol),
	}).Normalize()
}

func launchConnectionRecordFromDomain(conn domain.LaunchConnection) launchConnectionRecord {
	rec := launchConnectionRecord{
		ID:             conn.ID,
		Name:           conn.Name,
		Host:           conn.Target.Host,
		Port:           conn.Target.Port,
		TLS:            conn.Target.TLS,
		SNI:            conn.Target.SNI,
		ALPN:           conn.Target.ALPN,
		NegotiatedALPN: conn.NegotiatedALPN,
		Protocol:       string(conn.Protocol),
		State:          string(conn.State),
		Reason:         string(conn.Reason),
		OpenedAt:       conn.OpenedAt.UTC().Format(time.RFC3339Nano),
	}
	if conn.ClosedAt != nil {
		rec.ClosedAt = conn.ClosedAt.UTC().Format(time.RFC3339Nano)
	}
	return rec
}

// HandleLaunchConnectionOpened publishes launch.connection.opened once a
// launch connection opens.
func (s *Server) HandleLaunchConnectionOpened(conn domain.LaunchConnection) {
	s.events.publish("launch.connection.opened", launchConnectionRecordFromDomain(conn))
}

// HandleLaunchConnectionClosed publishes launch.connection.closed when a
// launch connection transitions to closed.
func (s *Server) HandleLaunchConnectionClosed(conn domain.LaunchConnection) {
	s.events.publish("launch.connection.closed", launchConnectionRecordFromDomain(conn))
}
