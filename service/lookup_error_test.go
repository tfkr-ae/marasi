package service

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

// failingNoteRepository has its pair but cannot read notes.
type failingNoteRepository struct {
	*stubTrafficRepository
}

func (failingNoteRepository) GetNote(uuid.UUID) (string, error) {
	return "", errors.New("disk I/O error")
}

// A missing row is a 404; a read that fails is a 500, never a 404.
func TestLookupErrors(t *testing.T) {
	t.Parallel()

	const (
		id            = "0193802f-f0e7-73d9-a764-06d21e367809"
		notFound      = "{\"error\":\"not_found\"}\n"
		internalError = "{\"error\":\"internal_server_error\"}\n"
	)
	conn, err := db.New(filepath.Join(t.TempDir(), "lookup.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("creating project: %v", err)
	}
	repo := db.NewProxyRepo(conn)
	server := newTestServer(&marasi.Proxy{TrafficRepo: repo, WebSocketRepo: repo, StreamRepo: repo}, func() {})
	routes := []struct{ method, path, body string }{
		{http.MethodGet, "/notes/" + id, ""},
		{http.MethodPut, "/notes/" + id, `{"note":"n"}`},
		{http.MethodDelete, "/notes/" + id, ""},
		{http.MethodGet, "/websocket/" + id, ""},
		{http.MethodGet, "/websocket/" + id + "/message", ""},
		{http.MethodPost, "/websocket/" + id + "/close", ""},
		{http.MethodPost, "/websocket/" + id + "/inject", `{"direction":"client","opcode":1,"payload":"aGk="}`},
		{http.MethodGet, "/traffic/" + id + "/websocket", ""},
		{http.MethodGet, "/stream/" + id + "/message", ""},
		{http.MethodPost, "/stream/" + id + "/cancel", ""},
	}
	for _, route := range routes {
		assertControlAPIResponse(t, requestControlAPI(server, route.method, route.path, route.body), http.StatusNotFound, notFound)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("closing project: %v", err)
	}
	for _, route := range routes {
		assertControlAPIResponse(t, requestControlAPI(server, route.method, route.path, route.body), http.StatusInternalServerError, internalError)
	}
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/notes", ""), http.StatusInternalServerError, internalError)

	// The pair is there and only its note cannot be read.
	stub := &stubTrafficRepository{row: &domain.RequestResponseRow{
		Request:  domain.ProxyRequest{ID: uuid.MustParse(id)},
		Metadata: map[string]any{"has_note": true},
	}}
	server = newTestServer(&marasi.Proxy{TrafficRepo: failingNoteRepository{stub}}, func() {})
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodDelete, "/notes/"+id, ""), http.StatusInternalServerError, internalError)
	assertControlAPIResponse(t, requestControlAPI(server, http.MethodPut, "/traffic/"+id+"/metadata", `{"a":1}`), http.StatusInternalServerError, internalError)
	if stub.row.Metadata["has_note"] != true {
		t.Fatalf("\nwanted:\nstored metadata unchanged\ngot:\n%v", stub.row.Metadata)
	}
}
