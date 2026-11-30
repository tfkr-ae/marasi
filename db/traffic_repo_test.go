package db

import (
	"bytes"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestTrafficRepo_InsertRequest(t *testing.T) {
	t.Parallel()
	t.Run("should insert request", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		wantID, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("creating uuid: %v", err)
		}

		wantTime := time.Now().UTC().Truncate(time.Millisecond)
		wantMeta := map[string]any{"key": "value"}
		wantRaw := []byte("GET / HTTP/1.1\r\nHost: marasi.app\r\n\r\n")

		req := &domain.ProxyRequest{
			ID:          wantID,
			Scheme:      "https",
			Method:      "GET",
			Host:        "marasi.app",
			Path:        "/",
			Raw:         wantRaw,
			Metadata:    wantMeta,
			RequestedAt: wantTime,
		}

		err = repo.InsertRequest(req)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		var got dbRequestResponse
		err = repo.dbConn.Get(&got, "SELECT * FROM request WHERE id = ?", wantID)
		if err != nil {
			t.Fatalf("getting inserted request: %v", err)
		}

		if got.ID != wantID {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantID, got.ID)
		}
		if got.Host != "marasi.app" {
			t.Fatalf("\nwanted:\nmarasi.app\ngot:\n%s", got.Host)
		}
		if !reflect.DeepEqual(got.Metadata, pairMetadata(wantMeta)) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantMeta, got.Metadata)
		}
		if !got.RequestedAt.Equal(wantTime) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantTime, got.RequestedAt)
		}
	})

	t.Run("should violate unique constraint if an existing ID is used", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		req := &domain.ProxyRequest{
			ID:          reqID,
			Scheme:      "https",
			Method:      "GET",
			Host:        "marasi.app",
			Path:        "/",
			Raw:         []byte("GET / HTTP/1.1\r\nHost: marasi.app\r\n\r\n"),
			Metadata:    make(map[string]any),
			RequestedAt: time.Now().UTC().Truncate(time.Millisecond),
		}

		err := repo.InsertRequest(req)

		if err == nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if !strings.Contains(err.Error(), "UNIQUE constraint failed") {
			t.Fatalf("\nwanted:\nerror containing 'UNIQUE constraint failed'\ngot:\n%v", err)
		}

	})
}

func TestTrafficRepo_InsertResponse(t *testing.T) {
	t.Parallel()
	t.Run("should update an existing request row with response data", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		want := &domain.ProxyResponse{
			ID:          reqID,
			Status:      "200 OK",
			StatusCode:  200,
			ContentType: "text/plain",
			Length:      "12",
			Raw:         []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nHello Marasi"),
			Metadata:    map[string]any{"key": "value"},
			RespondedAt: time.Now().UTC().Truncate(time.Millisecond),
		}

		err := repo.InsertResponse(want)
		if err != nil {
			t.Fatalf("inserting response : %v", err)
		}

		var got dbRequestResponse
		err = repo.dbConn.Get(&got, "SELECT * FROM request WHERE id = ?", reqID)
		if err != nil {
			t.Fatalf("getting updated request: %v", err)
		}

		if got.Status.String != want.Status {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want.Status, got.Status.String)
		}
		if got.StatusCode.Int64 != int64(want.StatusCode) {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", want.StatusCode, got.StatusCode.Int64)
		}
		if !bytes.Equal(got.ResponseRaw, want.Raw) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want.Raw, got.ResponseRaw)
		}
		if !got.RespondedAt.Time.Equal(want.RespondedAt) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want.RespondedAt, got.RespondedAt.Time)
		}
		if !reflect.DeepEqual(got.Metadata, pairMetadata(want.Metadata)) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want.Metadata, got.Metadata)
		}
	})

	t.Run("should keep a metadata key set while the pair was in flight", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		// The request-time context, as the proxy carries it to the response.
		context := map[string]any{"extension": "workshop", "nested": map[string]any{"a": 1}}
		if err := repo.UpdateMetadata(map[string]any{"extension": "workshop", "nested": map[string]any{"b": 2}, "tag": "set in flight"}, reqID); err != nil {
			t.Fatalf("UpdateMetadata() error = %v", err)
		}
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID: reqID, Status: "200 OK", StatusCode: 200, Raw: []byte("HTTP/1.1 200 OK\r\n\r\n"),
			Metadata: context, RespondedAt: time.Now(),
		}); err != nil {
			t.Fatalf("InsertResponse() error = %v", err)
		}

		got, err := repo.GetMetadata(reqID)
		if err != nil {
			t.Fatalf("GetMetadata() error = %v", err)
		}
		want := map[string]any{"extension": "workshop", "nested": map[string]any{"a": float64(1), "b": float64(2)}, "tag": "set in flight"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should return an error if request ID doesn't exist", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		nonExistentID := uuid.MustParse("0193802f-f0e7-73d9-a764-06d21e367809")
		resp := &domain.ProxyResponse{ID: nonExistentID, Status: "200 OK", StatusCode: 200}

		err := repo.InsertResponse(resp)
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !errors.Is(err, domain.ErrPairNotFound) {
			t.Fatalf("\nwanted:\nan error wrapping domain.ErrPairNotFound\ngot:\n%v", err)
		}
	})
}

func TestTrafficRepo_GetResponse(t *testing.T) {
	t.Parallel()
	t.Run("should get an existing response", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		want := insertTestResponseAndGet(t, repo, reqID, nil)

		got, err := repo.GetResponse(reqID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should return the stored prettified response", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		resp := &domain.ProxyResponse{
			ID: reqID, Status: "200 OK", StatusCode: 200, ContentType: "application/json", Length: "13",
			Raw:         []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{\"b\":2,\"a\":1}"),
			Prettified:  "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{\n  \"a\": 1,\n  \"b\": 2\n}",
			Metadata:    map[string]any{},
			RespondedAt: time.Now().UTC().Truncate(time.Millisecond),
		}
		if err := repo.InsertResponse(resp); err != nil {
			t.Fatalf("InsertResponse() error = %v", err)
		}

		got, err := repo.GetResponse(reqID)
		if err != nil {
			t.Fatalf("GetResponse() error = %v", err)
		}
		if got.Prettified != resp.Prettified {
			t.Fatalf("GetResponse() Prettified = %q, want %q", got.Prettified, resp.Prettified)
		}
	})

	t.Run("should return empty fields for a request with no response", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		want := &domain.ProxyResponse{
			ID:         reqID,
			Status:     "N/A",
			StatusCode: -1,
			Length:     "0",
			Metadata:   make(map[string]any),
			Raw:        nil,
		}

		got, err := repo.GetResponse(reqID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should return an error for a non-existent ID", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		nonExistentID := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")

		_, err := repo.GetResponse(nonExistentID)
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no rows") {
			t.Fatalf("\nwanted:\nsql.ErrNoRows\ngot:\n%v", err)
		}
	})
}

func TestTrafficRepo_GetRequestResponseRow(t *testing.T) {
	t.Parallel()
	t.Run("should get a full row with request, response, and note", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		resp := insertTestResponseAndGet(t, repo, reqID, nil)
		wantNote := "This is a test note"

		err := repo.UpdateNote(reqID, wantNote)
		if err != nil {
			t.Fatalf("updating note: %v", err)
		}

		reqRow, err := repo.GetRequestResponseRow(reqID)
		if err != nil {
			t.Fatalf("fetching request row: %v", err)
		}

		req := &reqRow.Request

		want := &domain.RequestResponseRow{
			Request:  *req,
			Response: *resp,
			Metadata: resp.Metadata,
			Note:     wantNote,
		}
		want.Metadata["has_note"] = float64(1)

		got, err := repo.GetRequestResponseRow(reqID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should get a row with request but no response and no note", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqMeta := map[string]any{"key": "value"}
		reqID := testRequest(t, repo, reqMeta)

		reqRow, err := repo.GetRequestResponseRow(reqID)
		if err != nil {
			t.Fatalf("fetching request row: %v", err)
		}

		want := &domain.RequestResponseRow{
			Request: reqRow.Request,
			Response: domain.ProxyResponse{
				ID:         reqID,
				Status:     "N/A",
				StatusCode: -1,
				Length:     "0",
				Metadata:   reqMeta,
				Raw:        nil,
			},
			Metadata: reqMeta,
			Note:     "",
		}

		got, err := repo.GetRequestResponseRow(reqID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should return an error for a non-existent ID", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		nonExistentID := uuid.MustParse("01938035-374f-7f6d-8e18-639a061b5c40")

		_, err := repo.GetRequestResponseRow(nonExistentID)
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no rows") {
			t.Fatalf("\nwanted:\nsql.ErrNoRows\ngot:\n%v", err)
		}
	})
}

func TestTrafficRepo_GetRequestResponseRows(t *testing.T) {
	t.Parallel()
	t.Run("should get multiple full rows with mixed details and notes", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID1 := testRequest(t, repo, nil)
		resp1 := insertTestResponseAndGet(t, repo, reqID1, nil)
		wantNote1 := "Note for first item"
		err := repo.UpdateNote(reqID1, wantNote1)
		if err != nil {
			t.Fatalf("updating note 1: %v", err)
		}

		reqMeta2 := map[string]any{"context": "batch_test"}
		reqID2 := testRequest(t, repo, reqMeta2)

		targetIDs := []uuid.UUID{reqID1, reqID2}

		got, err := repo.GetRequestResponseRows(targetIDs)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if len(got) != 2 {
			t.Fatalf("\nwanted:\n2 rows\ngot:\n%d rows", len(got))
		}

		if got[0].Response.Status != resp1.Status {
			t.Fatalf("\nwanted response status:\n%s\ngot:\n%s", resp1.Status, got[0].Response.Status)
		}
		if got[0].Note != wantNote1 {
			t.Fatalf("\nwanted note:\n%s\ngot:\n%s", wantNote1, got[0].Note)
		}

		if !reflect.DeepEqual(got[1].Metadata, reqMeta2) {
			t.Fatalf("\nwanted metadata:\n%v\ngot:\n%v", reqMeta2, got[1].Metadata)
		}
	})

	t.Run("should preserve the exact order of input IDs", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID1 := testRequest(t, repo, nil)
		reqID2 := testRequest(t, repo, nil)
		reqID3 := testRequest(t, repo, nil)

		forwardIDs := []uuid.UUID{reqID1, reqID2, reqID3}
		gotForward, err := repo.GetRequestResponseRows(forwardIDs)
		if err != nil {
			t.Fatalf("fetching forward order: %v", err)
		}

		if len(gotForward) != 3 || gotForward[0].Request.ID != reqID1 || gotForward[1].Request.ID != reqID2 || gotForward[2].Request.ID != reqID3 {
			t.Fatalf("forward order not preserved")
		}

		reverseIDs := []uuid.UUID{reqID3, reqID2, reqID1}
		gotReverse, err := repo.GetRequestResponseRows(reverseIDs)
		if err != nil {
			t.Fatalf("fetching reverse order: %v", err)
		}

		if len(gotReverse) != 3 || gotReverse[0].Request.ID != reqID3 || gotReverse[1].Request.ID != reqID2 || gotReverse[2].Request.ID != reqID1 {
			t.Fatalf("reverse order not preserved")
		}
	})

	t.Run("should return empty slice if slice parameter is empty", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		got, err := repo.GetRequestResponseRows([]uuid.UUID{})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if len(got) != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", len(got))
		}
	})

	t.Run("should return empty slice if none of the IDs exist", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		nonExistentID1 := uuid.New()
		nonExistentID2 := uuid.New()

		got, err := repo.GetRequestResponseRows([]uuid.UUID{nonExistentID1, nonExistentID2})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if len(got) != 0 {
			t.Fatalf("\nwanted:\n0 records\ngot:\n%d records", len(got))
		}
	})
}

func TestTrafficRepo_GetRequestResponseSummary(t *testing.T) {
	t.Parallel()
	t.Run("should return an empty slice if database is empty", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		summary, err := repo.GetRequestResponseSummary()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if len(summary) != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", len(summary))
		}
	})

	t.Run("should return summary for all requests, ordered ASC by ID", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID1 := testRequest(t, repo, map[string]any{"prettified-request": "pretty1"})
		time.Sleep(2 * time.Millisecond)

		reqID2 := testRequest(t, repo, map[string]any{"key": "val"})
		time.Sleep(2 * time.Millisecond)

		reqID3 := testRequest(t, repo, map[string]any{"prettified-response": "pretty3"})

		insertTestResponseAndGet(t, repo, reqID1, nil)
		insertTestResponseAndGet(t, repo, reqID3, map[string]any{"prettified-response": "pretty3-resp", "foo": "bar"})

		summary, err := repo.GetRequestResponseSummary()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if len(summary) != 3 {
			t.Fatalf("\nwanted:\n3\ngot:\n%d", len(summary))
		}

		if summary[0].ID != reqID1 {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", reqID1, summary[0].ID)
		}

		if summary[1].ID != reqID2 {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", reqID2, summary[1].ID)
		}

		if summary[2].ID != reqID3 {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", reqID3, summary[2].ID)
		}

		wantMeta := map[string]any{"foo": "bar"}
		if !reflect.DeepEqual(summary[2].Metadata, wantMeta) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantMeta, summary[2].Metadata)
		}

		wantMeta = map[string]any{}
		if !reflect.DeepEqual(summary[0].Metadata, wantMeta) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantMeta, summary[0].Metadata)
		}
	})
}

func TestTrafficRepo_GetMetadata(t *testing.T) {
	t.Parallel()
	t.Run("should get metadata for an existing request", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		wantMeta := map[string]any{"key1": "value1", "key2": float64(123)}
		reqID := testRequest(t, repo, wantMeta)

		got, err := repo.GetMetadata(reqID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if !reflect.DeepEqual(wantMeta, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantMeta, got)
		}
	})

	t.Run("should get empty metadata map for request with no metadata", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		wantMeta := make(map[string]any)

		got, err := repo.GetMetadata(reqID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if !reflect.DeepEqual(wantMeta, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantMeta, got)
		}
	})

	t.Run("should return an error for a non-existent ID", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		nonExistentID := uuid.MustParse("01938038-7090-785d-83b6-1216a6ca7052")

		_, err := repo.GetMetadata(nonExistentID)
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no rows") {
			t.Fatalf("\nwanted:\nsql.ErrNoRows\ngot:\n%v", err)
		}
	})
}

func TestTrafficRepo_UpdateMetadata(t *testing.T) {
	t.Parallel()
	t.Run("should update metadata for a single request", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, map[string]any{"initial": "value"})
		wantMeta := map[string]any{"updated": "new_value", "number": float64(42)}

		err := repo.UpdateMetadata(wantMeta, reqID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		got, err := repo.GetMetadata(reqID)
		if err != nil {
			t.Fatalf("getting metadata after update: %v", err)
		}

		if !reflect.DeepEqual(wantMeta, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantMeta, got)
		}
	})

	t.Run("should update metadata for multiple requests", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID1 := testRequest(t, repo, map[string]any{"id": "1"})
		reqID2 := testRequest(t, repo, map[string]any{"id": "2"})
		wantMeta := map[string]any{"batch": "updated"}

		err := repo.UpdateMetadata(wantMeta, reqID1, reqID2)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		got1, err := repo.GetMetadata(reqID1)
		if err != nil {
			t.Fatalf("getting metadata for req1: %v", err)
		}

		got2, err := repo.GetMetadata(reqID2)
		if err != nil {
			t.Fatalf("getting metadata for req2: %v", err)
		}

		if !reflect.DeepEqual(wantMeta, got1) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantMeta, got1)
		}

		if !reflect.DeepEqual(wantMeta, got2) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantMeta, got2)
		}
	})
}

func TestTrafficRepo_GetNotes(t *testing.T) {
	t.Parallel()
	t.Run("should return error if no note exists", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)

		_, err := repo.GetNote(reqID)
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}

		if !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no rows") {
			t.Fatalf("\nwanted:\nsql.ErrNoRows\ngot:\n%v", err)
		}
	})
}
func TestTrafficRepo_Notes(t *testing.T) {
	t.Parallel()
	t.Run("should add a new note", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		wantNote := "Marasi's note"

		err := repo.UpdateNote(reqID, wantNote)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		got, err := repo.GetNote(reqID)
		if err != nil {
			t.Fatalf("getting note after update: %v", err)
		}

		if got != wantNote {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", wantNote, got)
		}
	})

	t.Run("should update an existing note", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)

		err := repo.UpdateNote(reqID, "Initial note")
		if err != nil {
			t.Fatalf("inserting initial note: %v", err)
		}

		wantNote := "Marasi's updated note"

		err = repo.UpdateNote(reqID, wantNote)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		got, err := repo.GetNote(reqID)
		if err != nil {
			t.Fatalf("getting note after update: %v", err)
		}

		if got != wantNote {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", wantNote, got)
		}
	})
}

func TestTrafficRepo_NoteTriggers(t *testing.T) {
	t.Parallel()
	t.Run("adding a note should set has_note in request metadata", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)

		err := repo.UpdateNote(reqID, "This note should trigger")
		if err != nil {
			t.Fatalf("updating note: %v", err)
		}

		meta, err := repo.GetMetadata(reqID)
		if err != nil {
			t.Fatalf("getting metadata: %v", err)
		}

		hasNote, ok := meta["has_note"]
		if !ok {
			t.Fatalf("\nwanted:\nmetadata to have 'has_note' key\ngot:\nkey not found")
		}
		if hasNote != float64(1) {
			t.Fatalf("\nwanted:\ntrue\ngot:\n%v", hasNote)
		}
	})

	t.Run("updating a note to empty string should remove has_note", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)

		err := repo.UpdateNote(reqID, "This note will be removed")
		if err != nil {
			t.Fatalf("updating note: %v", err)
		}

		err = repo.UpdateNote(reqID, "")
		if err != nil {
			t.Fatalf("removing note: %v", err)
		}

		meta, err := repo.GetMetadata(reqID)
		if err != nil {
			t.Fatalf("getting metadata: %v", err)
		}

		if _, ok := meta["has_note"]; ok {
			t.Fatalf("\nwanted:\n'has_note' key to be removed\ngot:\nkey still exists")
		}
	})
}

func TestTrafficRepo_DeleteNote(t *testing.T) {
	t.Parallel()
	t.Run("should remove the note row and leave has_note absent", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		if err := repo.UpdateNote(reqID, "clear me"); err != nil {
			t.Fatalf("updating note: %v", err)
		}

		if err := repo.DeleteNote(reqID); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		_, err := repo.GetNote(reqID)
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}
		if !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no rows") {
			t.Fatalf("\nwanted:\nsql.ErrNoRows\ngot:\n%v", err)
		}

		meta, err := repo.GetMetadata(reqID)
		if err != nil {
			t.Fatalf("getting metadata: %v", err)
		}
		if _, ok := meta["has_note"]; ok {
			t.Fatalf("\nwanted:\n'has_note' key to be removed\ngot:\nkey still exists")
		}
	})

	t.Run("should return an error when no note row exists", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		reqID := testRequest(t, repo, nil)
		err := repo.DeleteNote(reqID)
		if err == nil {
			t.Fatalf("\nwanted:\nerror\ngot:\nnil")
		}
		if !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no rows") {
			t.Fatalf("\nwanted:\nsql.ErrNoRows\ngot:\n%v", err)
		}
	})
}

func TestTrafficRepo_ListNotes(t *testing.T) {
	t.Parallel()
	t.Run("should return an empty page if no notes exist", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		_ = testRequest(t, repo, nil)

		items, nextCursor, err := repo.ListNotes(nil, 200)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", len(items))
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should return a pair after a note is set", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		id := testRequest(t, repo, nil)
		if err := repo.UpdateNote(id, "needs review"); err != nil {
			t.Fatalf("updating note: %v", err)
		}

		items, nextCursor, err := repo.ListNotes(nil, 200)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 1 {
			t.Fatalf("\nwanted:\n1\ngot:\n%d", len(items))
		}
		if items[0].ID != id {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", id, items[0].ID)
		}
		if items[0].Note != "needs review" {
			t.Fatalf("\nwanted:\nneeds review\ngot:\n%s", items[0].Note)
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should omit missing and empty notes and return newest first", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		oldest := testRequest(t, repo, nil)
		if err := repo.UpdateNote(oldest, "oldest"); err != nil {
			t.Fatalf("updating note: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		_ = testRequest(t, repo, nil)
		time.Sleep(2 * time.Millisecond)
		empty := testRequest(t, repo, nil)
		if err := repo.UpdateNote(empty, ""); err != nil {
			t.Fatalf("updating empty note: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		newest := testRequest(t, repo, nil)
		if err := repo.UpdateNote(newest, "newest"); err != nil {
			t.Fatalf("updating note: %v", err)
		}

		items, nextCursor, err := repo.ListNotes(nil, 200)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 2 {
			t.Fatalf("\nwanted:\n2\ngot:\n%d", len(items))
		}
		if items[0].ID != newest || items[0].Note != "newest" {
			t.Fatalf("\nwanted:\n%v newest\ngot:\n%v %s", newest, items[0].ID, items[0].Note)
		}
		if items[1].ID != oldest || items[1].Note != "oldest" {
			t.Fatalf("\nwanted:\n%v oldest\ngot:\n%v %s", oldest, items[1].ID, items[1].Note)
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should set next cursor to the last item when another page exists", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		oldest := testRequest(t, repo, nil)
		if err := repo.UpdateNote(oldest, "oldest"); err != nil {
			t.Fatalf("updating note: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		middle := testRequest(t, repo, nil)
		if err := repo.UpdateNote(middle, "middle"); err != nil {
			t.Fatalf("updating note: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		newest := testRequest(t, repo, nil)
		if err := repo.UpdateNote(newest, "newest"); err != nil {
			t.Fatalf("updating note: %v", err)
		}

		items, nextCursor, err := repo.ListNotes(nil, 2)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 2 {
			t.Fatalf("\nwanted:\n2\ngot:\n%d", len(items))
		}
		if items[0].ID != newest || items[1].ID != middle {
			t.Fatalf("\nwanted:\n%v then %v\ngot:\n%v", newest, middle, idsOf(items))
		}
		if nextCursor == nil || *nextCursor != middle {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", middle, nextCursor)
		}

		older, olderNext, err := repo.ListNotes(nextCursor, 2)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(older) != 1 {
			t.Fatalf("\nwanted:\n1\ngot:\n%d", len(older))
		}
		if older[0].ID != oldest || older[0].Note != "oldest" {
			t.Fatalf("\nwanted:\n%v oldest\ngot:\n%v %s", oldest, older[0].ID, older[0].Note)
		}
		if olderNext != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", olderNext)
		}
	})

	t.Run("should not change an older page when newer notes are inserted", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		oldest := testRequest(t, repo, nil)
		if err := repo.UpdateNote(oldest, "oldest"); err != nil {
			t.Fatalf("updating note: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		middle := testRequest(t, repo, nil)
		if err := repo.UpdateNote(middle, "middle"); err != nil {
			t.Fatalf("updating note: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		newest := testRequest(t, repo, nil)
		if err := repo.UpdateNote(newest, "newest"); err != nil {
			t.Fatalf("updating note: %v", err)
		}

		first, nextCursor, err := repo.ListNotes(nil, 2)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(first) != 2 || first[0].ID != newest || first[1].ID != middle {
			t.Fatalf("\nwanted:\n%v then %v\ngot:\n%v", newest, middle, idsOf(first))
		}
		if nextCursor == nil || *nextCursor != middle {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", middle, nextCursor)
		}

		time.Sleep(2 * time.Millisecond)
		later := testRequest(t, repo, nil)
		if err := repo.UpdateNote(later, "later"); err != nil {
			t.Fatalf("updating note: %v", err)
		}

		older, olderNext, err := repo.ListNotes(nextCursor, 2)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(older) != 1 || older[0].ID != oldest {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", oldest, idsOf(older))
		}
		if olderNext != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", olderNext)
		}
	})

	t.Run("should include in-flight rows and omit prettified metadata keys", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		id := testRequest(t, repo, map[string]any{
			"foo":                 "bar",
			"prettified-request":  "pretty-req",
			"prettified-response": "pretty-res",
		})
		if err := repo.UpdateNote(id, "in flight"); err != nil {
			t.Fatalf("updating note: %v", err)
		}

		items, nextCursor, err := repo.ListNotes(nil, 200)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 1 || items[0].ID != id {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", id, idsOf(items))
		}
		if items[0].StatusCode != -1 {
			t.Fatalf("\nwanted:\n-1\ngot:\n%d", items[0].StatusCode)
		}
		if !items[0].RespondedAt.IsZero() {
			t.Fatalf("\nwanted:\nzero responded_at\ngot:\n%v", items[0].RespondedAt)
		}
		if items[0].Note != "in flight" {
			t.Fatalf("\nwanted:\nin flight\ngot:\n%s", items[0].Note)
		}
		wantMeta := map[string]any{"foo": "bar", "has_note": float64(1)}
		if !reflect.DeepEqual(items[0].Metadata, wantMeta) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantMeta, items[0].Metadata)
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})
}

func TestTrafficRepo_SearchByMetadata(t *testing.T) {
	t.Parallel()
	t.Run("should return matching requests", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		targetValue := "frontend"
		otherValue := "backend"
		path := "$.service"

		reqID1 := testRequest(t, repo, map[string]any{"service": targetValue, "id": 1.0})
		_ = testRequest(t, repo, map[string]any{"service": otherValue, "id": 2.0})
		reqID3 := testRequest(t, repo, map[string]any{"service": targetValue, "id": 3.0})

		allSummaries, err := repo.GetRequestResponseSummary()
		if err != nil {
			t.Fatalf("getting summaries for setup: %v", err)
		}

		want := []*domain.RequestResponseSummary{allSummaries[0], allSummaries[2]}

		got, err := repo.SearchByMetadata(path, targetValue)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if len(got) != 2 {
			t.Fatalf("\nwanted:\n2\ngot:\n%d", len(got))
		}

		if got[0].ID != reqID1 {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", reqID1, got[0].ID)
		}
		if got[1].ID != reqID3 {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", reqID3, got[1].ID)
		}

		if !reflect.DeepEqual(want, got) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should return empty slice if no matches found", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		testRequest(t, repo, map[string]any{"key": "value"})

		got, err := repo.SearchByMetadata("$.non_existent", "value")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if len(got) != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", len(got))
		}
	})

	t.Run("should return empty slice for invalid json path", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		invalidPath := ".badpath"

		got, err := repo.SearchByMetadata(invalidPath, "value")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if len(got) != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", len(got))
		}
	})
}

func TestTrafficRepo_ListTraffic(t *testing.T) {
	t.Parallel()
	t.Run("should return an empty page if database is empty", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		items, nextCursor, _, err := listPage(repo, nil, 200, "")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 0 {
			t.Fatalf("\nwanted:\n0\ngot:\n%d", len(items))
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should return newest first and a null next cursor when all rows fit", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		older := testRequest(t, repo, nil)
		time.Sleep(2 * time.Millisecond)
		newer := testRequest(t, repo, nil)
		insertTestResponseAndGet(t, repo, newer, nil)

		items, nextCursor, _, err := listPage(repo, nil, 200, "")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 2 {
			t.Fatalf("\nwanted:\n2\ngot:\n%d", len(items))
		}
		if items[0].ID != newer {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", newer, items[0].ID)
		}
		if items[1].ID != older {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", older, items[1].ID)
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should set next cursor to the last item when another page exists", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		oldest := testRequest(t, repo, nil)
		time.Sleep(2 * time.Millisecond)
		middle := testRequest(t, repo, nil)
		time.Sleep(2 * time.Millisecond)
		newest := testRequest(t, repo, nil)

		items, nextCursor, _, err := listPage(repo, nil, 2, "")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 2 {
			t.Fatalf("\nwanted:\n2\ngot:\n%d", len(items))
		}
		if items[0].ID != newest {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", newest, items[0].ID)
		}
		if items[1].ID != middle {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", middle, items[1].ID)
		}
		if nextCursor == nil {
			t.Fatal("\nwanted:\nnext cursor\ngot:\nnil")
		}

		older, olderNext, _, err := listPage(repo, nextCursor, 2, "")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(older) != 1 {
			t.Fatalf("\nwanted:\n1\ngot:\n%d", len(older))
		}
		if older[0].ID != oldest {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", oldest, older[0].ID)
		}
		if olderNext != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", olderNext)
		}
	})

	t.Run("should not change an older page when newer rows are inserted", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		oldest := testRequest(t, repo, nil)
		time.Sleep(2 * time.Millisecond)
		middle := testRequest(t, repo, nil)
		time.Sleep(2 * time.Millisecond)
		newest := testRequest(t, repo, nil)

		first, nextCursor, _, err := listPage(repo, nil, 2, "")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(first) != 2 || first[0].ID != newest || first[1].ID != middle {
			t.Fatalf("\nwanted:\n%v then %v\ngot:\n%v", newest, middle, idsOf(first))
		}
		if nextCursor == nil {
			t.Fatal("\nwanted:\nnext cursor\ngot:\nnil")
		}

		time.Sleep(2 * time.Millisecond)
		_ = testRequest(t, repo, nil)

		older, olderNext, _, err := listPage(repo, nextCursor, 2, "")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(older) != 1 {
			t.Fatalf("\nwanted:\n1\ngot:\n%d", len(older))
		}
		if older[0].ID != oldest {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", oldest, older[0].ID)
		}
		if olderNext != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", olderNext)
		}
	})

	t.Run("should include in-flight rows with status code -1", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		id := testRequest(t, repo, nil)

		items, nextCursor, _, err := listPage(repo, nil, 200, "")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 1 {
			t.Fatalf("\nwanted:\n1\ngot:\n%d", len(items))
		}
		if items[0].ID != id {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", id, items[0].ID)
		}
		if items[0].StatusCode != -1 {
			t.Fatalf("\nwanted:\n-1\ngot:\n%d", items[0].StatusCode)
		}
		if !items[0].RespondedAt.IsZero() {
			t.Fatalf("\nwanted:\nzero responded_at\ngot:\n%v", items[0].RespondedAt)
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should omit prettified metadata keys", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		id := testRequest(t, repo, map[string]any{
			"foo":                 "bar",
			"prettified-request":  "pretty-req",
			"prettified-response": "pretty-res",
		})

		items, _, _, err := listPage(repo, nil, 200, "")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 1 || items[0].ID != id {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", id, idsOf(items))
		}
		wantMeta := map[string]any{"foo": "bar"}
		if !reflect.DeepEqual(items[0].Metadata, wantMeta) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantMeta, items[0].Metadata)
		}
	})

	t.Run("should match host exactly and case-sensitively", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		matching := insertTraffic(t, repo, "GET", "example.com", "/")
		time.Sleep(2 * time.Millisecond)
		_ = insertTraffic(t, repo, "GET", "Example.com", "/")
		time.Sleep(2 * time.Millisecond)
		_ = insertTraffic(t, repo, "GET", "other.com", "/")

		items, nextCursor, _, err := listPage(repo, nil, 200, `host = "example.com"`)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 1 {
			t.Fatalf("\nwanted:\n1\ngot:\n%d", len(items))
		}
		if items[0].ID != matching {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", matching, items[0].ID)
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should match method exactly in any case", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		upper := insertTraffic(t, repo, "POST", "example.com", "/")
		time.Sleep(2 * time.Millisecond)
		lower := insertTraffic(t, repo, "post", "example.com", "/")
		time.Sleep(2 * time.Millisecond)
		_ = insertTraffic(t, repo, "GET", "example.com", "/")
		time.Sleep(2 * time.Millisecond)
		_ = insertTraffic(t, repo, "POSTX", "example.com", "/")

		items, nextCursor, _, err := listPage(repo, nil, 200, `method = "PosT"`)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if got, want := idsOf(items), []uuid.UUID{lower, upper}; !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should match status code exactly", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		matching := insertTraffic(t, repo, "GET", "example.com", "/")
		insertTrafficResponse(t, repo, matching, 200)
		time.Sleep(2 * time.Millisecond)
		notFound := insertTraffic(t, repo, "GET", "example.com", "/")
		insertTrafficResponse(t, repo, notFound, 404)
		time.Sleep(2 * time.Millisecond)
		_ = insertTraffic(t, repo, "GET", "example.com", "/")

		items, nextCursor, _, err := listPage(repo, nil, 200, `status_code = 200`)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 1 {
			t.Fatalf("\nwanted:\n1\ngot:\n%d", len(items))
		}
		if items[0].ID != matching {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", matching, items[0].ID)
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should match a path prefix with a trailing wildcard including the query string", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		matching := insertTraffic(t, repo, "GET", "example.com", "/api/users?id=1")
		time.Sleep(2 * time.Millisecond)
		_ = insertTraffic(t, repo, "GET", "example.com", "/api/v2/users")
		time.Sleep(2 * time.Millisecond)
		_ = insertTraffic(t, repo, "GET", "example.com", "/users?id=1")

		items, nextCursor, _, err := listPage(repo, nil, 200, `path = "/api/users*"`)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 1 {
			t.Fatalf("\nwanted:\n1\ngot:\n%d", len(items))
		}
		if items[0].ID != matching {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", matching, items[0].ID)
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should AND conditions joined by AND or whitespace", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		matching := insertTraffic(t, repo, "POST", "example.com", "/api/users")
		insertTrafficResponse(t, repo, matching, 200)
		time.Sleep(2 * time.Millisecond)
		wrongMethod := insertTraffic(t, repo, "GET", "example.com", "/api/users")
		insertTrafficResponse(t, repo, wrongMethod, 200)
		time.Sleep(2 * time.Millisecond)
		wrongHost := insertTraffic(t, repo, "POST", "other.com", "/api/users")
		insertTrafficResponse(t, repo, wrongHost, 200)
		time.Sleep(2 * time.Millisecond)
		wrongPath := insertTraffic(t, repo, "POST", "example.com", "/other")
		insertTrafficResponse(t, repo, wrongPath, 200)
		time.Sleep(2 * time.Millisecond)
		wrongStatus := insertTraffic(t, repo, "POST", "example.com", "/api/users")
		insertTrafficResponse(t, repo, wrongStatus, 404)

		items, nextCursor, _, err := listPage(repo, nil, 200, `host = "example.com" AND method = "POST" path = "/api*" AND status_code = 200`)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 1 {
			t.Fatalf("\nwanted:\n1\ngot:\n%d", len(items))
		}
		if items[0].ID != matching {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", matching, items[0].ID)
		}
		if nextCursor != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", nextCursor)
		}
	})

	t.Run("should page a queried list with a cursor", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		oldest := insertTraffic(t, repo, "GET", "example.com", "/")
		time.Sleep(2 * time.Millisecond)
		_ = insertTraffic(t, repo, "GET", "other.com", "/")
		time.Sleep(2 * time.Millisecond)
		middle := insertTraffic(t, repo, "GET", "example.com", "/")
		time.Sleep(2 * time.Millisecond)
		newest := insertTraffic(t, repo, "GET", "example.com", "/")

		query := `host = "example.com"`
		items, nextCursor, _, err := listPage(repo, nil, 2, query)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(items) != 2 {
			t.Fatalf("\nwanted:\n2\ngot:\n%d", len(items))
		}
		if items[0].ID != newest {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", newest, items[0].ID)
		}
		if items[1].ID != middle {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", middle, items[1].ID)
		}
		if nextCursor == nil {
			t.Fatal("\nwanted:\nnext cursor\ngot:\nnil")
		}

		older, olderNext, _, err := listPage(repo, nextCursor, 2, query)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(older) != 1 {
			t.Fatalf("\nwanted:\n1\ngot:\n%d", len(older))
		}
		if older[0].ID != oldest {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", oldest, older[0].ID)
		}
		if olderNext != nil {
			t.Fatalf("\nwanted:\nnil next_cursor\ngot:\n%v", olderNext)
		}
	})
}

func idsOf(items []*domain.RequestResponseSummary) []uuid.UUID {
	ids := make([]uuid.UUID, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	return ids
}

func insertTraffic(t *testing.T, repo *Repository, method, host, path string) uuid.UUID {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("creating uuid: %v", err)
	}
	req := &domain.ProxyRequest{
		ID:          id,
		Scheme:      "https",
		Method:      method,
		Host:        host,
		Path:        path,
		Raw:         []byte("GET / HTTP/1.1\r\n\r\n"),
		Metadata:    map[string]any{},
		RequestedAt: time.Now(),
	}
	if err := repo.InsertRequest(req); err != nil {
		t.Fatalf("inserting request: %v", err)
	}
	return id
}

func insertTrafficResponse(t *testing.T, repo *Repository, id uuid.UUID, statusCode int) {
	t.Helper()
	resp := &domain.ProxyResponse{
		ID:          id,
		Status:      "OK",
		StatusCode:  statusCode,
		ContentType: "text/plain",
		Length:      "0",
		Raw:         []byte{},
		Metadata:    map[string]any{},
		RespondedAt: time.Now().UTC().Truncate(time.Millisecond),
	}
	if err := repo.InsertResponse(resp); err != nil {
		t.Fatalf("inserting response: %v", err)
	}
}

func TestTrafficRepo_CountContentTypes(t *testing.T) {
	t.Parallel()
	insertWithContentType := func(t *testing.T, repo *Repository, contentType string) {
		t.Helper()
		id := testRequest(t, repo, nil)
		err := repo.InsertResponse(&domain.ProxyResponse{
			ID:          id,
			Status:      "200 OK",
			StatusCode:  200,
			ContentType: contentType,
			Length:      "0",
			Raw:         []byte("HTTP/1.1 200 OK\r\n\r\n"),
			Metadata:    make(map[string]any),
			RespondedAt: time.Now(),
		})
		if err != nil {
			t.Fatalf("inserting response: %v", err)
		}
	}

	t.Run("should return an empty slice if database is empty", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		got, err := repo.CountContentTypes()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(got.Counts) != 0 || !got.Complete[domain.JobSitemap] {
			t.Fatalf("\nwanted:\nno counts from a complete sitemap\ngot:\n%+v", got)
		}
	})

	t.Run("should count each content type, ordered by count desc then content type asc", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		for range 3 {
			insertWithContentType(t, repo, "text/html")
		}
		for range 2 {
			insertWithContentType(t, repo, "image/png")
		}
		for range 2 {
			insertWithContentType(t, repo, "application/json")
		}
		insertWithContentType(t, repo, "text/css")

		got, err := repo.CountContentTypes()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		want := []*domain.ContentTypeCount{
			{ContentType: "text/html", Count: 3},
			{ContentType: "application/json", Count: 2},
			{ContentType: "image/png", Count: 2},
			{ContentType: "text/css", Count: 1},
		}
		if !reflect.DeepEqual(got.Counts, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", contentTypeCounts(want), contentTypeCounts(got.Counts))
		}
	})

	t.Run("should count in-flight, empty, and null content types as one empty entry", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		_ = testRequest(t, repo, nil)
		_ = testRequest(t, repo, nil)
		insertWithContentType(t, repo, "")
		nullID := testRequest(t, repo, nil)
		_, err := repo.dbConn.Exec("UPDATE request SET content_type = NULL WHERE id = ?", nullID)
		if err != nil {
			t.Fatalf("setting null content type: %v", err)
		}
		insertWithContentType(t, repo, "text/html")

		got, err := repo.CountContentTypes()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		want := []*domain.ContentTypeCount{
			{ContentType: "", Count: 4},
			{ContentType: "text/html", Count: 1},
		}
		if !reflect.DeepEqual(got.Counts, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", contentTypeCounts(want), contentTypeCounts(got.Counts))
		}
	})

	t.Run("should count pairs the sitemap job has not reached, and report it incomplete", func(t *testing.T) {
		path := t.TempDir() + "/project.marasi"
		repo := openTestProjectFile(t, path)
		insertUnlinkedPair(t, repo, "https://api.x.com/users/42", "application/json", 200)
		insertUnlinkedPair(t, repo, "https://api.x.com/users/43", "application/json", 503)
		insertUnlinkedPair(t, repo, "https://cdn.x.com/logo.png", "image/png", 200)
		insertUnlinkedPair(t, repo, "https://cdn.x.com/", "", 0)
		repo = reopenProject(t, repo)
		insertWithContentType(t, repo, "image/png")

		want := []*domain.ContentTypeCount{
			{ContentType: "application/json", Count: 2},
			{ContentType: "image/png", Count: 2},
			{ContentType: "", Count: 1},
		}
		got, err := repo.CountContentTypes()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if !reflect.DeepEqual(got.Counts, want) || got.Complete[domain.JobSitemap] {
			t.Fatalf("\nwanted:\n%v from an incomplete sitemap\ngot:\n%v %v", contentTypeCounts(want), contentTypeCounts(got.Counts), got.Complete)
		}

		runSitemapJob(t, repo, 2)

		got, err = repo.CountContentTypes()
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if !reflect.DeepEqual(got.Counts, want) || !got.Complete[domain.JobSitemap] {
			t.Fatalf("\nwanted:\n%v from a complete sitemap\ngot:\n%v %v", contentTypeCounts(want), contentTypeCounts(got.Counts), got.Complete)
		}
	})
}

func contentTypeCounts(counts []*domain.ContentTypeCount) []domain.ContentTypeCount {
	values := make([]domain.ContentTypeCount, len(counts))
	for i, count := range counts {
		values[i] = *count
	}
	return values
}
