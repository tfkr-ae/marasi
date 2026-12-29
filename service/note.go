package service

import (
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

type noteBody struct {
	ID   uuid.UUID `json:"id"`
	Note string    `json:"note"`
}

type noteList struct {
	Items      []noteListItem `json:"items"`
	NextCursor *uuid.UUID     `json:"next_cursor"`
}

type noteListItem struct {
	trafficSummary
	Note string `json:"note"`
}

// noteCleared is the DELETE /notes/{id} response body and the note.deleted
// event.
type noteCleared struct {
	ID uuid.UUID `json:"id"`
}

var errInvalidNoteRequest = errors.New("invalid note request")

// notesListInput is the query of GET /notes.
type notesListInput struct {
	Limit  int        `json:"limit,omitempty" jsonschema:"pairs per page, 1 to 500; default 200"`
	Cursor *uuid.UUID `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page, for older pairs"`
	optionalProjectToken
}

var _ = declareTool(routeTool[notesListInput, noteList](toolSpec{
	name:   "notes_list",
	route:  "GET /notes",
	effect: toolReads,
	description: `List the notes on captured traffic: every request/response pair that has a note, with its full text, newest pair first. ` +
		`Use it to see what was already remarked on. To search note text, use traffic_list with q note:"text".`,
}))

// notesGetInput is the path of GET /notes/{id}.
type notesGetInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the pair, from traffic_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[notesGetInput, noteBody](toolSpec{
	name:   "notes_get",
	route:  "GET /notes/{id}",
	effect: toolReads,
	description: `Read the note on one captured request/response pair. ` +
		`not_found means the pair has no note, or does not exist. traffic_get returns the note too, empty when there is none.`,
}))

// notesSetInput is the path and body of PUT /notes/{id}.
type notesSetInput struct {
	ID   uuid.UUID `json:"id" jsonschema:"id of the pair, from traffic_list"`
	Note string    `json:"note" jsonschema:"the whole new note, not empty"`
	requiredProjectToken
}

var _ = declareTool(routeTool[notesSetInput, noteBody](toolSpec{
	name:   "notes_set",
	route:  "PUT /notes/{id}",
	effect: toolDestroys,
	description: `Write a note on a captured request/response pair, replacing the one it has. ` +
		`To add to a note and keep its text, or to annotate many pairs, use traffic_bulk_note with append. To remove a note, use notes_clear: an empty note is refused. ` +
		`A note is a remark on one pair; record what you tested in a test case and a confirmed vulnerability in a finding.`,
}))

// notesClearInput is the path of DELETE /notes/{id}.
type notesClearInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the pair, from notes_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[notesClearInput, noteCleared](toolSpec{
	name:   "notes_clear",
	route:  "DELETE /notes/{id}",
	effect: toolDestroys,
	description: `Delete (clear) the note on one captured pair. The pair itself stays. ` +
		`not_found means the pair has no note, or does not exist. To clear many at once, use traffic_bulk_note with clear.`,
}))

func addNoteRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /notes/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		note, err := repo.GetNote(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, noteBody{ID: id, Note: note})
	})
	mux.HandleFunc("GET /notes", func(w http.ResponseWriter, r *http.Request) {
		limit, cursor, err := parseNewestFirstPage(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		items, nextCursor, err := repo.ListNotes(cursor, limit)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, noteListFromSummaries(items, nextCursor))
	})
	mux.HandleFunc("PUT /notes/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		note, err := decodeNoteBody(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_note_request")
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetRequestResponseRow(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.UpdateNote(id, note); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		response := noteBody{ID: id, Note: note}
		events.publish("note.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /notes/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetRequestResponseRow(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if _, err := repo.GetNote(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.DeleteNote(id); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		response := noteCleared{ID: id}
		events.publish("note.deleted", response)
		writeJSON(w, r, http.StatusOK, response)
	})
}

func noteListFromSummaries(items []*domain.RequestResponseSummary, nextCursor *uuid.UUID) noteList {
	list := make([]noteListItem, 0, len(items))
	for _, item := range items {
		list = append(list, noteListItem{
			trafficSummary: trafficSummaryFromDomain(item),
			Note:           item.Note,
		})
	}
	return noteList{Items: list, NextCursor: nextCursor}
}

func decodeNoteBody(r *http.Request) (string, error) {
	var body struct {
		Note *string `json:"note"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) || body.Note == nil || *body.Note == "" {
		return "", errInvalidNoteRequest
	}
	return *body.Note, nil
}
