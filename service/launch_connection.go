package service

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// launchConnectionRecord is the control API JSON shape of a launch connection.
type launchConnectionRecord struct {
	ID       uuid.UUID `json:"id"`
	Name     string    `json:"name"`
	Host     string    `json:"host"`
	Port     int       `json:"port"`
	TLS      bool      `json:"tls"`
	SNI      string    `json:"sni,omitempty"`
	Protocol string    `json:"protocol,omitempty"`
	State    string    `json:"state"`
	Reason   string    `json:"reason,omitempty"`
	OpenedAt string    `json:"opened_at"`
	ClosedAt string    `json:"closed_at,omitempty"`
}

type launchConnectionList struct {
	Items []launchConnectionRecord `json:"items"`
}

// launchConnectionClosed is the 409 conflict response when closing an already
// closed launch connection, carrying its closed record next to the error code.
type launchConnectionClosed struct {
	Error string `json:"error"`
	launchConnectionRecord
}

var errInvalidLaunchConnectionRequest = errors.New("invalid launch connection request")

func addLaunchConnectionRoutes(raw *http.ServeMux, proxy *marasi.Proxy) {
	raw.HandleFunc("POST /launch/connection", func(w http.ResponseWriter, r *http.Request) {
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
		conns := proxy.LaunchConnections()
		items := make([]launchConnectionRecord, 0, len(conns))
		for _, conn := range conns {
			items = append(items, launchConnectionRecordFromDomain(conn))
		}
		writeJSON(w, r, http.StatusOK, launchConnectionList{Items: items})
	})

	raw.HandleFunc("GET /launch/connection/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			writeLaunchError(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		conn, err := proxy.GetLaunchConnection(id)
		if errors.Is(err, domain.ErrLaunchConnectionNotFound) {
			writeLaunchError(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err != nil {
			writeLaunchError(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, launchConnectionRecordFromDomain(conn))
	})

	raw.HandleFunc("POST /launch/connection/{id}/close", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			writeLaunchError(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		conn, err := proxy.CloseLaunchConnection(id)
		switch {
		case errors.Is(err, domain.ErrLaunchConnectionNotFound):
			writeLaunchError(w, r, http.StatusNotFound, "not_found")
		case errors.Is(err, domain.ErrLaunchConnectionClosed):
			writeJSON(w, r, http.StatusConflict, launchConnectionClosed{
				Error:                  "connection_closed",
				launchConnectionRecord: launchConnectionRecordFromDomain(conn),
			})
		case err != nil:
			writeLaunchError(w, r, http.StatusInternalServerError, "internal_server_error")
		default:
			writeJSON(w, r, http.StatusOK, launchConnectionRecordFromDomain(conn))
		}
	})
}

func decodeLaunchConnectionOpen(r *http.Request) (domain.LaunchConnectionOptions, error) {
	if r.Body == nil {
		return domain.LaunchConnectionOptions{}, errInvalidLaunchConnectionRequest
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var body struct {
		Host     string `json:"host"`
		Port     *int   `json:"port"`
		TLS      bool   `json:"tls"`
		SNI      string `json:"sni"`
		Protocol string `json:"protocol"`
		Name     string `json:"name"`
	}
	if err := decoder.Decode(&body); err != nil {
		return domain.LaunchConnectionOptions{}, errInvalidLaunchConnectionRequest
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return domain.LaunchConnectionOptions{}, errInvalidLaunchConnectionRequest
	}

	targetReq := launchTargetRequest{
		Host: body.Host,
		Port: body.Port,
		TLS:  body.TLS,
		SNI:  body.SNI,
	}
	target, err := targetReq.toDomain()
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
		ID:       conn.ID,
		Name:     conn.Name,
		Host:     conn.Target.Host,
		Port:     conn.Target.Port,
		TLS:      conn.Target.TLS,
		SNI:      conn.Target.SNI,
		Protocol: string(conn.Protocol),
		State:    string(conn.State),
		Reason:   string(conn.Reason),
		OpenedAt: conn.OpenedAt.UTC().Format(time.RFC3339Nano),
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
