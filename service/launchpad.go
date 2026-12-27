package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	armorymanager "github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

type launchpadSummary struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
}

// launchpadListItem is one launchpad in the GET /launchpad response body.
type launchpadListItem struct {
	launchpadSummary
	EntryCount     int  `json:"entry_count"`      // number of linked request/response pairs
	LastStatusCode *int `json:"last_status_code"` // newest entry's status code; null if empty or in flight
}

type launchpadList struct {
	Items []launchpadListItem `json:"items"`
}

// launchpadEntry is one entry in the GET /launchpad/{id} response body.
type launchpadEntry struct {
	trafficSummary
	Name string `json:"name"` // the entry's name in this launchpad; empty if none
}

type launchpadDetail struct {
	launchpadSummary
	Items []launchpadEntry `json:"items"`
	Index trafficIndex     `json:"index"`
	// Sitemap is set when the query has a sitemap condition.
	Sitemap *jobCompleteness `json:"sitemap,omitempty"`
}

type launchpadMutation struct {
	Name        *string
	Description *string
}

type launchpadLink struct {
	LaunchpadID uuid.UUID `json:"launchpad_id"`
	RequestID   uuid.UUID `json:"request_id"`
}

// launchpadEntryRenamed is the POST /launchpad/{id}/link/{request_id} response
// body and the launchpad.entry_renamed event data.
type launchpadEntryRenamed struct {
	launchpadLink
	Name string `json:"name"` // the stored name; empty if cleared
}

// launchpadEntriesMoved is the POST /launchpad/{id}/move response body and
// the launchpad.entries_moved event data. RequestIDs are the moved pairs in
// their new entry order.
type launchpadEntriesMoved struct {
	SourceLaunchpadID uuid.UUID   `json:"source_launchpad_id"`
	TargetLaunchpadID uuid.UUID   `json:"target_launchpad_id"`
	RequestIDs        []uuid.UUID `json:"request_ids"`
}

var errInvalidLaunchpadRequest = errors.New("invalid launchpad request")

func addLaunchpadRoutes(mux routeMux, raw *http.ServeMux, projects *ProjectLifecycle, runID func() string, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /launchpad", func(w http.ResponseWriter, r *http.Request) {
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		launchpads, err := repo.GetLaunchpads()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		items := make([]launchpadListItem, 0, len(launchpads))
		for _, launchpad := range launchpads {
			items = append(items, launchpadListItem{
				launchpadSummary: launchpadSummaryFromDomain(launchpad),
				EntryCount:       launchpad.EntryCount,
				LastStatusCode:   launchpad.LastStatusCode,
			})
		}
		writeJSON(w, r, http.StatusOK, launchpadList{Items: items})
	})

	mux.HandleFunc("POST /launchpad", func(w http.ResponseWriter, r *http.Request) {
		mutation, err := decodeLaunchpadMutation(r, true)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		description := ""
		if mutation.Description != nil {
			description = *mutation.Description
		}
		id, err := repo.CreateLaunchpad(*mutation.Name, description)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		response := launchpadSummary{ID: id, Name: *mutation.Name, Description: description}
		events.publish("launchpad.created", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	// GET /launchpad/search runs q over every launchpad's entries and returns
	// {launchpad_id: [request_id…]}, entries in launchpad order, for each
	// launchpad with a match. A pair linked to several launchpads appears
	// under each; linked originals count, though they carry no launchpad_id.
	// Registered before GET /launchpad/{id} so the literal segment reads first.
	mux.HandleFunc("GET /launchpad/search", func(w http.ResponseWriter, r *http.Request) {
		launchpadRepo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		trafficRepo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		matches, err := searchLaunchpads(launchpadRepo, trafficRepo, r.URL.Query().Get("q"))
		if err != nil {
			writeQueryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, matches)
	})

	mux.HandleFunc("GET /launchpad/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		launchpad, err := repo.GetLaunchpad(id)
		if err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		members, complete, err := repo.GetLaunchpadRequests(id, r.URL.Query().Get("q"), r.URL.Query()["exclude"], r.URL.Query().Get("order_by"))
		var queryErr *domain.QueryError
		if errors.As(err, &queryErr) {
			writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_query", Message: queryErr.Message, Position: queryErr.Position})
			return
		}
		if err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		entries := make([]launchpadEntry, 0, len(members))
		for _, member := range members {
			entries = append(entries, launchpadEntry{trafficSummary: trafficSummaryFromDomain(member), Name: member.EntryName})
		}
		writeJSON(w, r, http.StatusOK, launchpadDetail{
			launchpadSummary: launchpadSummaryFromDomain(launchpad),
			Items:            entries,
			Index:            trafficIndex{Complete: searchComplete(complete)},
			Sitemap:          sitemapCompleteness(complete),
		})
	})

	mux.HandleFunc("POST /launchpad/{id}/link", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		requestID, err := decodeLaunchpadLink(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetLaunchpad(id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		trafficRepo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := trafficRepo.GetRequestResponseRow(requestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.LinkRequestToLaunchpad(requestID, id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadLink{LaunchpadID: id, RequestID: requestID}
		events.publish("launchpad.linked", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /launchpad/{id}/link/{request_id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		requestID, ok := parsePathID(w, r, "request_id")
		if !ok {
			return
		}
		name, err := decodeLaunchpadEntryName(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err := repo.RenameLaunchpadEntry(id, requestID, name); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadEntryRenamed{launchpadLink: launchpadLink{LaunchpadID: id, RequestID: requestID}, Name: name}
		events.publish("launchpad.entry_renamed", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /launchpad/{id}/link/{request_id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		requestID, ok := parsePathID(w, r, "request_id")
		if !ok {
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetLaunchpad(id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		if err := proxy.UnlinkRequestFromLaunchpad(requestID, id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadLink{LaunchpadID: id, RequestID: requestID}
		events.publish("launchpad.unlinked", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /launchpad/{id}/move", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		move, err := decodeLaunchpadMove(r, id)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		moved, err := proxy.MoveLaunchpadEntries(move)
		if err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadEntriesMoved{SourceLaunchpadID: move.SourceID, TargetLaunchpadID: move.TargetID, RequestIDs: moved}
		events.publish("launchpad.entries_moved", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	// Launch runs its proxy exchange in a background goroutine, which admits on
	// its own. When X-Marasi-Project-Token is provided we admit before decoding
	// so stale tokens wait through a switch and fail with 409 project_changed;
	// otherwise we validate the request shape first, then admit before touching
	// project state or starting the launch.
	raw.HandleFunc("POST /launchpad/{id}/launch", func(w http.ResponseWriter, r *http.Request) {
		var release func()
		if hasProjectTokenHeader(r) {
			var admitted bool
			release, admitted = admitProjectWork(projects, runID, w, r)
			if !admitted {
				return
			}
			defer release()
		}
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		decoded, err := decodeLaunchpadLaunch(r)
		if errors.Is(err, domain.ErrInvalidLaunchALPN) {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_launchpad_request", err.Error())
			return
		}
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		if release == nil {
			var admitted bool
			release, admitted = admitProjectWork(projects, runID, w, r)
			if !admitted {
				return
			}
			defer release()
		}
		if decoded.framing != "" {
			// A message-form body is encoded before anything is sent, so
			// one that does not encode sends nothing.
			encoded, err := armorymanager.EncodeMessageForm(string(decoded.raw), decoded.framing, proxy.ProtoSchemas())
			if err != nil {
				writeRefusal(w, r, http.StatusBadRequest, "invalid_launchpad_request", err.Error())
				return
			}
			decoded.raw = []byte(encoded)
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetLaunchpad(id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		launchID, err := proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:          decoded.raw,
			LaunchpadID:  id,
			Mode:         decoded.mode,
			UseHTTPS:     decoded.useHTTPS,
			Target:       decoded.target,
			ConnectionID: decoded.connectionID,
			ReadTimeout:  decoded.readTimeout,
		})
		if err != nil {
			switch {
			case errors.Is(err, domain.ErrLaunchConnectionNotFound):
				writeRefusal(w, r, http.StatusNotFound, "not_found", err.Error())
			case errors.Is(err, domain.ErrLaunchConnectionBusy):
				writeRefusal(w, r, http.StatusConflict, "connection_busy", err.Error())
			case errors.Is(err, domain.ErrLaunchConnectionClosed):
				writeRefusal(w, r, http.StatusConflict, "connection_closed", err.Error())
			case errors.Is(err, domain.ErrLaunchConnectionProtocolMismatch), errors.Is(err, domain.ErrInvalidLaunchALPN):
				writeRefusal(w, r, http.StatusBadRequest, "invalid_launchpad_request", err.Error())
			default:
				writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			}
			return
		}
		writeJSON(w, r, http.StatusOK, launchStarted{LaunchID: launchID, Status: string(domain.LaunchPending)})
	})

	mux.HandleFunc("POST /launchpad/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		mutation, err := decodeLaunchpadMutation(r, false)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_launchpad_request")
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err := repo.UpdateLaunchpad(id, mutation.Name, mutation.Description); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		launchpad, err := repo.GetLaunchpad(id)
		if err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := launchpadSummaryFromDomain(launchpad)
		events.publish("launchpad.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /launchpad/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetLaunchpadRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		// The repository's delete has no not-found sentinel, so the 404 comes
		// from this read, as on the link routes.
		if _, err := repo.GetLaunchpad(id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		if err := proxy.DeleteLaunchpad(id); err != nil {
			writeLaunchpadRepositoryError(w, r, err)
			return
		}
		response := struct {
			ID uuid.UUID `json:"id"`
		}{ID: id}
		events.publish("launchpad.deleted", response)
		writeJSON(w, r, http.StatusOK, response)
	})
}

func launchpadSummaryFromDomain(launchpad *domain.Launchpad) launchpadSummary {
	return launchpadSummary{ID: launchpad.ID, Name: launchpad.Name, Description: launchpad.Description}
}

func decodeLaunchpadMutation(r *http.Request, requireName bool) (launchpadMutation, error) {
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || fields == nil {
		return launchpadMutation{}, errInvalidLaunchpadRequest
	}
	var mutation launchpadMutation
	for name, raw := range fields {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return launchpadMutation{}, errInvalidLaunchpadRequest
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return launchpadMutation{}, errInvalidLaunchpadRequest
		}
		switch name {
		case "name":
			mutation.Name = &value
		case "description":
			mutation.Description = &value
		default:
			return launchpadMutation{}, errInvalidLaunchpadRequest
		}
	}
	if requireName && mutation.Name == nil || mutation.Name != nil && *mutation.Name == "" {
		return launchpadMutation{}, errInvalidLaunchpadRequest
	}
	return mutation, nil
}

func decodeLaunchpadLink(r *http.Request) (uuid.UUID, error) {
	var body struct {
		RequestID string `json:"request_id"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return uuid.Nil, errInvalidLaunchpadRequest
	}
	requestID, err := uuid.Parse(body.RequestID)
	if err != nil {
		return uuid.Nil, errInvalidLaunchpadRequest
	}
	return requestID, nil
}

// decodeLaunchpadEntryName reads an entry's new name. The name is required, so
// a body that leaves it out does not clear it; an empty one does.
func decodeLaunchpadEntryName(r *http.Request) (string, error) {
	var body struct {
		Name *string `json:"name"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.Name == nil {
		return "", errInvalidLaunchpadRequest
	}
	return *body.Name, nil
}

// decodeLaunchpadMove reads a move of entries out of launchpad sourceID. The
// target defaults to the source and the entry to place them before to none,
// the end.
func decodeLaunchpadMove(r *http.Request, sourceID uuid.UUID) (domain.LaunchpadMove, error) {
	var body struct {
		RequestIDs        []uuid.UUID `json:"request_ids"`
		TargetLaunchpadID *uuid.UUID  `json:"target_launchpad_id"`
		BeforeRequestID   *uuid.UUID  `json:"before_request_id"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return domain.LaunchpadMove{}, errInvalidLaunchpadRequest
	}
	if len(body.RequestIDs) == 0 {
		return domain.LaunchpadMove{}, errInvalidLaunchpadRequest
	}
	move := domain.LaunchpadMove{SourceID: sourceID, TargetID: sourceID, RequestIDs: body.RequestIDs}
	if body.TargetLaunchpadID != nil {
		move.TargetID = *body.TargetLaunchpadID
	}
	if body.BeforeRequestID != nil {
		move.BeforeID = *body.BeforeRequestID
	}
	return move, nil
}

type launchTargetRequest struct {
	Host string `json:"host"`
	Port *int   `json:"port"`
	TLS  bool   `json:"tls"`
	SNI  string `json:"sni"`
	// ALPN is nil when omitted and empty when the client sends [].
	ALPN []string `json:"alpn"`
}

func (req *launchTargetRequest) toDomain() (domain.LaunchTarget, error) {
	port := 0
	if req.Port != nil {
		if *req.Port < 1 || *req.Port > 65535 {
			return domain.LaunchTarget{}, domain.ErrInvalidLaunchTarget
		}
		port = *req.Port
	}
	return (domain.LaunchTarget{
		Host: req.Host,
		Port: port,
		TLS:  req.TLS,
		SNI:  req.SNI,
		ALPN: req.ALPN,
	}).Normalize()
}

type decodedLaunchRequest struct {
	raw          []byte
	mode         domain.LaunchMode
	useHTTPS     bool
	framing      stream.Framing
	target       *domain.LaunchTarget
	connectionID *uuid.UUID
	readTimeout  *time.Duration
}

// decodeLaunchpadLaunch reads a launch body: the raw request, optional mode
// ("normal" default or "raw"), whether its scheme is https, an optional
// explicit launch target or launch connection id, optional read_timeout_ms
// (raw launches only), and the framing of a message-form body (normal launches
// only, empty for raw bytes).
func decodeLaunchpadLaunch(r *http.Request) (decodedLaunchRequest, error) {
	var body struct {
		Raw           string               `json:"raw"`
		Mode          *string              `json:"mode"`
		Scheme        *string              `json:"scheme"`
		Framing       stream.Framing       `json:"framing"`
		Target        *launchTargetRequest `json:"target"`
		ConnectionID  *string              `json:"connection_id"`
		ReadTimeoutMS *int                 `json:"read_timeout_ms"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return decodedLaunchRequest{}, errInvalidLaunchpadRequest
	}

	decoded := decodedLaunchRequest{mode: domain.LaunchModeNormal}
	if body.Mode != nil {
		switch *body.Mode {
		case string(domain.LaunchModeNormal):
			decoded.mode = domain.LaunchModeNormal
		case string(domain.LaunchModeRaw):
			decoded.mode = domain.LaunchModeRaw
		default:
			return decodedLaunchRequest{}, errInvalidLaunchpadRequest
		}
	}

	if body.ConnectionID != nil {
		parsed, err := uuid.Parse(*body.ConnectionID)
		if err != nil {
			return decodedLaunchRequest{}, errInvalidLaunchpadRequest
		}
		if body.Target != nil && body.Target.ALPN != nil {
			return decodedLaunchRequest{}, fmt.Errorf("%w: alpn cannot be combined with connection_id; it is chosen when the connection opens", domain.ErrInvalidLaunchALPN)
		}
		if body.Target != nil || body.Scheme != nil {
			return decodedLaunchRequest{}, errInvalidLaunchpadRequest
		}
		decoded.connectionID = &parsed
	}

	if decoded.mode == domain.LaunchModeRaw {
		if body.Target == nil && decoded.connectionID == nil {
			return decodedLaunchRequest{}, errInvalidLaunchpadRequest
		}
		if body.Framing != "" {
			return decodedLaunchRequest{}, errInvalidLaunchpadRequest
		}
		if body.ReadTimeoutMS != nil {
			if *body.ReadTimeoutMS < 0 {
				return decodedLaunchRequest{}, errInvalidLaunchpadRequest
			}
			d := time.Duration(*body.ReadTimeoutMS) * time.Millisecond
			decoded.readTimeout = &d
		}
	} else if body.ReadTimeoutMS != nil {
		return decodedLaunchRequest{}, errInvalidLaunchpadRequest
	}

	if decoded.connectionID == nil {
		if body.Target != nil {
			target, err := body.Target.toDomain()
			if errors.Is(err, domain.ErrInvalidLaunchALPN) {
				return decodedLaunchRequest{}, err
			}
			if err != nil {
				return decodedLaunchRequest{}, errInvalidLaunchpadRequest
			}
			decoded.target = &target
			decoded.useHTTPS = target.TLS
			if body.Scheme != nil {
				if *body.Scheme != "http" && *body.Scheme != "https" {
					return decodedLaunchRequest{}, errInvalidLaunchpadRequest
				}
				if (*body.Scheme == "https") != target.TLS {
					return decodedLaunchRequest{}, errInvalidLaunchpadRequest
				}
			}
		} else {
			if body.Scheme == nil || (*body.Scheme != "http" && *body.Scheme != "https") {
				return decodedLaunchRequest{}, errInvalidLaunchpadRequest
			}
			decoded.useHTTPS = *body.Scheme == "https"
		}
	}

	raw, err := base64.StdEncoding.DecodeString(body.Raw)
	if err != nil {
		return decodedLaunchRequest{}, errInvalidLaunchpadRequest
	}
	decoded.raw = raw
	decoded.framing = body.Framing
	return decoded, nil
}

func writeLaunchpadRepositoryError(w http.ResponseWriter, r *http.Request, err error) {
	var pending *domain.LaunchPendingError
	if errors.As(err, &pending) {
		writeLaunchPending(w, r, pending)
		return
	}
	if errors.Is(err, domain.ErrLaunchpadNotFound) {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return
	}
	if errors.Is(err, domain.ErrLaunchpadNotLinked) {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return
	}
	if errors.Is(err, domain.ErrLaunchpadAlreadyLinked) {
		writeErrorCode(w, r, http.StatusConflict, "already_linked")
		return
	}
	if errors.Is(err, domain.ErrInvalidPlacement) {
		writeErrorCode(w, r, http.StatusBadRequest, "invalid_placement")
		return
	}
	writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
}
