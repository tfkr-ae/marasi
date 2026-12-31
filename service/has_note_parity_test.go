package service

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

func TestHasNoteEndpointParityAndReopen(t *testing.T) {
	t.Parallel()

	if APILevel != 1 {
		t.Fatalf("APILevel = %d, want 1", APILevel)
	}

	projectPath := filepath.Join(t.TempDir(), "has-note-parity.marasi")
	openServer := func() (*db.Repository, *Server) {
		t.Helper()
		conn, err := db.New(projectPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		repo := db.NewProxyRepo(conn)
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		return repo, server
	}

	repo, server := openServer()
	closed := false
	defer func() {
		if !closed {
			_ = repo.Close()
		}
	}()

	insertPair := func(path string) uuid.UUID {
		t.Helper()
		id := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Millisecond)
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID: id, Scheme: "https", Method: "GET", Host: "parity.example", Path: path,
			Raw: []byte("GET " + path + " HTTP/1.1\r\nHost: parity.example\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now,
		}); err != nil {
			t.Fatalf("InsertRequest(%s): %v", path, err)
		}
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID: id, Status: "200 OK", StatusCode: 200, ContentType: "text/plain", Length: "2",
			Raw: []byte("HTTP/1.1 200 OK\r\n\r\nok"), Metadata: map[string]any{}, RespondedAt: now,
		}); err != nil {
			t.Fatalf("InsertResponse(%s): %v", path, err)
		}
		return id
	}

	assertAllEndpoints := func(srv *Server, id uuid.UUID, wantMeta map[string]any, stage string) {
		t.Helper()

		// 1. GET /traffic
		listResp := requestControlAPI(srv, http.MethodGet, "/traffic?limit=50", "")
		if listResp.Code != http.StatusOK {
			t.Fatalf("%s: GET /traffic status = %d: %s", stage, listResp.Code, listResp.Body.String())
		}
		var listBody struct {
			Items []struct {
				ID       uuid.UUID      `json:"id"`
				Metadata map[string]any `json:"metadata"`
			} `json:"items"`
		}
		if err := json.Unmarshal(listResp.Body.Bytes(), &listBody); err != nil {
			t.Fatalf("%s: decode GET /traffic: %v", stage, err)
		}
		foundList := false
		for _, item := range listBody.Items {
			if item.ID == id {
				foundList = true
				if !reflect.DeepEqual(item.Metadata, wantMeta) {
					t.Fatalf("%s: GET /traffic metadata = %#v, want %#v", stage, item.Metadata, wantMeta)
				}
			}
		}
		if !foundList {
			t.Fatalf("%s: pair %s not found in GET /traffic", stage, id)
		}

		// 2. GET /traffic/{id}
		getResp := requestControlAPI(srv, http.MethodGet, "/traffic/"+id.String(), "")
		if getResp.Code != http.StatusOK {
			t.Fatalf("%s: GET /traffic/{id} status = %d: %s", stage, getResp.Code, getResp.Body.String())
		}
		var detail struct {
			Metadata map[string]any `json:"metadata"`
		}
		if err := json.Unmarshal(getResp.Body.Bytes(), &detail); err != nil {
			t.Fatalf("%s: decode GET /traffic/{id}: %v", stage, err)
		}
		if !reflect.DeepEqual(detail.Metadata, wantMeta) {
			t.Fatalf("%s: GET /traffic/{id} metadata = %#v, want %#v", stage, detail.Metadata, wantMeta)
		}

		// 3. POST /traffic/read
		readResp := requestControlAPI(srv, http.MethodPost, "/traffic/read", fmt.Sprintf(`{"ids":[%q],"raw":false}`, id))
		if readResp.Code != http.StatusOK {
			t.Fatalf("%s: POST /traffic/read status = %d: %s", stage, readResp.Code, readResp.Body.String())
		}
		var readBody struct {
			Items []struct {
				Metadata map[string]any `json:"metadata"`
			} `json:"items"`
		}
		if err := json.Unmarshal(readResp.Body.Bytes(), &readBody); err != nil {
			t.Fatalf("%s: decode POST /traffic/read: %v", stage, err)
		}
		if len(readBody.Items) != 1 || !reflect.DeepEqual(readBody.Items[0].Metadata, wantMeta) {
			t.Fatalf("%s: POST /traffic/read metadata = %#v, want %#v", stage, readBody.Items, wantMeta)
		}

		// 4. GET /traffic/{id}/metadata
		metaResp := requestControlAPI(srv, http.MethodGet, "/traffic/"+id.String()+"/metadata", "")
		if metaResp.Code != http.StatusOK {
			t.Fatalf("%s: GET /traffic/{id}/metadata status = %d: %s", stage, metaResp.Code, metaResp.Body.String())
		}
		var gotMeta map[string]any
		if err := json.Unmarshal(metaResp.Body.Bytes(), &gotMeta); err != nil {
			t.Fatalf("%s: decode GET /traffic/{id}/metadata: %v", stage, err)
		}
		if !reflect.DeepEqual(gotMeta, wantMeta) {
			t.Fatalf("%s: GET /traffic/{id}/metadata = %#v, want %#v", stage, gotMeta, wantMeta)
		}
	}

	singleID := insertPair("/single")
	bulkID := insertPair("/bulk")
	legacyID := insertPair("/legacy")

	// Fresh pairs have no has_note.
	assertAllEndpoints(server, singleID, map[string]any{}, "initial")

	// Single add, edit, metadata PUT while noted, empty-string update, and delete.
	requireStatus(t, requestControlAPI(server, http.MethodPut, "/notes/"+singleID.String(), `{"note":"v1"}`), http.StatusOK)
	assertAllEndpoints(server, singleID, map[string]any{"has_note": float64(1)}, "after single add")

	requireStatus(t, requestControlAPI(server, http.MethodPut, "/notes/"+singleID.String(), `{"note":"v2"}`), http.StatusOK)
	assertAllEndpoints(server, singleID, map[string]any{"has_note": float64(1)}, "after single edit")

	putMetaResp := requestControlAPI(server, http.MethodPut, "/traffic/"+singleID.String()+"/metadata", `{"tag":"alpha","has_note":false}`)
	assertControlAPIResponse(t, putMetaResp, http.StatusOK, `{"has_note":1,"tag":"alpha"}`+"\n")
	assertAllEndpoints(server, singleID, map[string]any{"tag": "alpha", "has_note": float64(1)}, "after PUT metadata while noted")

	if err := repo.UpdateNote(singleID, ""); err != nil {
		t.Fatalf("UpdateNote empty: %v", err)
	}
	assertAllEndpoints(server, singleID, map[string]any{"tag": "alpha"}, "after empty-string note")

	requireStatus(t, requestControlAPI(server, http.MethodPut, "/notes/"+singleID.String(), `{"note":"v3"}`), http.StatusOK)
	assertAllEndpoints(server, singleID, map[string]any{"tag": "alpha", "has_note": float64(1)}, "after re-add")

	requireStatus(t, requestControlAPI(server, http.MethodDelete, "/notes/"+singleID.String(), ""), http.StatusOK)
	assertAllEndpoints(server, singleID, map[string]any{"tag": "alpha"}, "after single delete")

	// Bulk append & clear.
	requireStatus(t, requestControlAPI(server, http.MethodPost, "/traffic/bulk/note",
		fmt.Sprintf(`{"selection":{"ids":[%q,%q]},"append":"bulk text"}`, bulkID, legacyID)), http.StatusOK)
	assertAllEndpoints(server, bulkID, map[string]any{"has_note": float64(1)}, "after bulk append")

	// Simulate legacy $.has_note stored directly in request.metadata for legacyID, then clear its note.
	rawDB, err := sql.Open("sqlite", projectPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.Exec(`UPDATE request SET metadata = '{"has_note":1,"legacy":"yes"}' WHERE id = ?`, legacyID.String()); err != nil {
		_ = rawDB.Close()
		t.Fatalf("injecting legacy metadata: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("closing rawDB: %v", err)
	}
	assertAllEndpoints(server, legacyID, map[string]any{"has_note": float64(1), "legacy": "yes"}, "legacy with note")

	requireStatus(t, requestControlAPI(server, http.MethodPost, "/traffic/bulk/note",
		fmt.Sprintf(`{"selection":{"ids":[%q]},"clear":true}`, legacyID)), http.StatusOK)
	assertAllEndpoints(server, legacyID, map[string]any{"legacy": "yes"}, "legacy after bulk clear")

	// Reopen project file and confirm parity across all endpoints.
	if err := repo.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed = true
	repo2, server2 := openServer()
	defer repo2.Close()

	assertAllEndpoints(server2, singleID, map[string]any{"tag": "alpha"}, "reopen single")
	assertAllEndpoints(server2, bulkID, map[string]any{"has_note": float64(1)}, "reopen bulk noted")
	assertAllEndpoints(server2, legacyID, map[string]any{"legacy": "yes"}, "reopen legacy cleared")
}
