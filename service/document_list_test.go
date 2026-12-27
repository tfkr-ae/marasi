package service

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	_ "modernc.org/sqlite"
)

func createTestDocument(t *testing.T, server *Server, ownerPath, payload string) domain.Document {
	t.Helper()
	res := requestControlAPI(server, http.MethodPost, "/documents/"+ownerPath, payload)
	if res.Code != http.StatusOK {
		t.Fatalf("creating document at %s: wanted 200, got %d %s", ownerPath, res.Code, res.Body)
	}
	var doc domain.Document
	decodeResponse(t, res, &doc)
	return doc
}

func TestDocumentListMetadataAndFiltering(t *testing.T) {
	t.Parallel()

	t.Run("should return empty metadata list with null next_cursor when owner has no documents", func(t *testing.T) {
		server := newDocumentServer(t)

		res := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app", "")
		assertControlAPIResponse(t, res, http.StatusOK, "{\"items\":[],\"next_cursor\":null}\n")
	})

	t.Run("should list owner metadata ordered updated_at DESC, reorder on update and rename, filter by kind, and isolate owners", func(t *testing.T) {
		server := newDocumentServer(t)

		// Create documents under client/marasi-app with distinct timestamps.
		docA := createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"Alpha","body":{"a":1}}`)
		time.Sleep(2 * time.Millisecond)
		docB := createTestDocument(t, server, "client/marasi-app", `{"kind":"recipe","name":"Beta","body":{"b":2}}`)
		time.Sleep(2 * time.Millisecond)
		docC := createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"Gamma","body":{"c":3}}`)

		// Create documents under other owners (must never leak into marasi-app).
		_ = createTestDocument(t, server, "client/other-app", `{"kind":"drawing","name":"Other","body":{}}`)
		extID := uuid.New()
		extDoc := createTestDocument(t, server, "extension/"+strings.ToUpper(extID.String()), `{"kind":"drawing","name":"Ext","body":{"e":1}}`)

		// Default list returns metadata only (no body key), ordered newest-updated first: C, B, A.
		res := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app", "")
		if res.Code != http.StatusOK {
			t.Fatalf("wanted: 200\ngot: %d %s", res.Code, res.Body)
		}
		var rawPage struct {
			Items      []map[string]any `json:"items"`
			NextCursor *string          `json:"next_cursor"`
		}
		decodeResponse(t, res, &rawPage)
		if rawPage.NextCursor != nil {
			t.Fatalf("wanted: nil next_cursor\ngot: %q", *rawPage.NextCursor)
		}
		if len(rawPage.Items) != 3 {
			t.Fatalf("wanted: 3 items\ngot: %d (%s)", len(rawPage.Items), res.Body)
		}
		wantOrder := []string{docC.ID.String(), docB.ID.String(), docA.ID.String()}
		for i, wantID := range wantOrder {
			if rawPage.Items[i]["id"] != wantID {
				t.Fatalf("item %d: wanted id %s, got %v", i, wantID, rawPage.Items[i]["id"])
			}
			if _, hasBody := rawPage.Items[i]["body"]; hasBody {
				t.Fatalf("item %d: wanted metadata only without body key\ngot: %v", i, rawPage.Items[i])
			}
			for _, field := range []string{"owner_type", "owner_id", "kind", "name", "revision", "data_version", "body_size", "attachment_count", "created_at", "updated_at"} {
				if _, ok := rawPage.Items[i][field]; !ok {
					t.Fatalf("item %d:\nwanted:\nmetadata field %q present\ngot:\n%v", i, field, rawPage.Items[i])
				}
			}
		}

		// Update docA -> docA moves to the front: A, C, B.
		time.Sleep(2 * time.Millisecond)
		updRes := requestControlAPI(server, http.MethodPut, "/documents/client/marasi-app/"+docA.ID.String(), `{"body":{"a":2}}`)
		if updRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 updating docA\ngot:\n%d %s", updRes.Code, updRes.Body)
		}

		// Rename docB -> docB moves to the front: B, A, C.
		time.Sleep(2 * time.Millisecond)
		renRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app/"+docB.ID.String()+"/rename", `{"name":"Beta Renamed"}`)
		if renRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 renaming docB\ngot:\n%d %s", renRes.Code, renRes.Body)
		}

		afterMut := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app", "")
		var mutPage struct {
			Items []domain.DocumentMetadata `json:"items"`
		}
		decodeResponse(t, afterMut, &mutPage)
		gotIDs := []uuid.UUID{mutPage.Items[0].ID, mutPage.Items[1].ID, mutPage.Items[2].ID}
		wantMutIDs := []uuid.UUID{docB.ID, docA.ID, docC.ID}
		for i := range wantMutIDs {
			if gotIDs[i] != wantMutIDs[i] {
				t.Fatalf("after update+rename:\nwanted:\n%v\ngot:\n%v", wantMutIDs, gotIDs)
			}
		}
		if mutPage.Items[0].Name != "Beta Renamed" || mutPage.Items[0].Revision != 2 {
			t.Fatalf("\nwanted:\nname=\"Beta Renamed\" rev=2\ngot:\n%+v", mutPage.Items[0])
		}
		if mutPage.Items[1].BodySize != int64(len(`{"a":2}`)) || mutPage.Items[1].Revision != 2 {
			t.Fatalf("\nwanted:\nbody_size=%d rev=2\ngot:\n%+v", len(`{"a":2}`), mutPage.Items[1])
		}

		// Filter by ?kind=drawing -> returns A, C (newest-updated first).
		drawingRes := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app?kind=drawing", "")
		if drawingRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", drawingRes.Code, drawingRes.Body)
		}
		var drawingPage struct {
			Items      []domain.DocumentMetadata `json:"items"`
			NextCursor *string                   `json:"next_cursor"`
		}
		decodeResponse(t, drawingRes, &drawingPage)
		if len(drawingPage.Items) != 2 || drawingPage.Items[0].ID != docA.ID || drawingPage.Items[1].ID != docC.ID || drawingPage.NextCursor != nil {
			t.Fatalf("\nwanted:\n[%s, %s] with nil next_cursor\ngot:\n%+v", docA.ID, docC.ID, drawingPage)
		}

		// Unknown kind returns empty list.
		emptyKind := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app?kind=unknown", "")
		assertControlAPIResponse(t, emptyKind, http.StatusOK, "{\"items\":[],\"next_cursor\":null}\n")

		// Extension owner list normalizes uppercase UUID and returns only its document.
		extRes := requestControlAPI(server, http.MethodGet, "/documents/extension/"+strings.ToUpper(extID.String()), "")
		if extRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", extRes.Code, extRes.Body)
		}
		var extPage struct {
			Items []domain.DocumentMetadata `json:"items"`
		}
		decodeResponse(t, extRes, &extPage)
		if len(extPage.Items) != 1 || extPage.Items[0].ID != extDoc.ID || extPage.Items[0].OwnerID != extID.String() {
			t.Fatalf("\nwanted:\n[%s] with owner_id=%s\ngot:\n%+v", extDoc.ID, extID, extPage)
		}

		// Reserved client/marasi is allowed on GET list and returns empty list.
		reservedRes := requestControlAPI(server, http.MethodGet, "/documents/client/marasi", "")
		assertControlAPIResponse(t, reservedRes, http.StatusOK, "{\"items\":[],\"next_cursor\":null}\n")
	})

	t.Run("should return 404 not_found when listing without an open project", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{}, func() {})
		res := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app", "")
		assertControlAPIError(t, res, http.StatusNotFound, "not_found")
	})
}

func TestDocumentListCursorPaginationAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("should paginate across multiple pages with opaque cursor and preserve kind filter", func(t *testing.T) {
		server := newDocumentServer(t)

		var wantDrawingIDs []uuid.UUID
		for i := range 5 {
			doc := createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"D","body":{"i":`+string(rune('0'+i))+`}}`)
			wantDrawingIDs = append(wantDrawingIDs, doc.ID)
			time.Sleep(2 * time.Millisecond)
		}
		// Interleave a recipe that should be skipped when filtering kind=drawing.
		_ = createTestDocument(t, server, "client/marasi-app", `{"kind":"recipe","name":"R","body":{}}`)
		slices.Reverse(wantDrawingIDs) // updated_at DESC

		var gotIDs []uuid.UUID
		var cursor string
		pages := 0
		for {
			path := "/documents/client/marasi-app?kind=drawing&limit=2"
			if cursor != "" {
				path += "&cursor=" + url.QueryEscape(cursor)
			}
			res := requestControlAPI(server, http.MethodGet, path, "")
			if res.Code != http.StatusOK {
				t.Fatalf("page %d: wanted 200, got %d %s", pages+1, res.Code, res.Body)
			}
			var page domain.DocumentListPage
			decodeResponse(t, res, &page)
			pages++
			for _, item := range page.Items {
				gotIDs = append(gotIDs, item.ID)
				if len(item.Body) != 0 {
					t.Fatalf("page %d: wanted metadata only, got body %s", pages, item.Body)
				}
			}
			if page.NextCursor == nil {
				break
			}
			if pages > 5 {
				t.Fatalf("\nwanted:\npagination to finish within 5 pages\ngot:\n%d pages", pages)
			}
			cursor = *page.NextCursor
		}

		if pages != 3 {
			t.Fatalf("wanted: 3 pages for 5 items at limit=2\ngot: %d pages", pages)
		}
		if !slices.Equal(gotIDs, wantDrawingIDs) {
			t.Fatalf("wanted ids: %v\ngot ids: %v", wantDrawingIDs, gotIDs)
		}
	})

	t.Run("should paginate deterministically by id DESC when updated_at timestamps are identical", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "project.marasi")
		repo := openTestRepository(t, dbPath)
		defer repo.Close()
		server := newTestServer(&marasi.Proxy{DocumentRepo: repo}, func() {})

		ids := make([]uuid.UUID, 0, 4)
		for i := range 4 {
			doc := createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"SameTime","body":{"n":`+string(rune('0'+i))+`}}`)
			ids = append(ids, doc.ID)
		}

		// Force identical updated_at on all 4 documents to exercise (updated_at, id) tie-breaking.
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("opening sqlite directly: %v", err)
		}
		defer rawDB.Close()
		if _, err := rawDB.Exec(`UPDATE documents SET updated_at = '2026-12-27T12:00:00.000000000Z'`); err != nil {
			t.Fatalf("setting identical updated_at: %v", err)
		}

		wantIDs := slices.Clone(ids)
		slices.SortFunc(wantIDs, func(a, b uuid.UUID) int {
			return strings.Compare(b.String(), a.String()) // id DESC
		})

		// Walk page-by-page at limit=1 and limit=2 and verify exact id DESC order.
		for _, tc := range []struct {
			limit     string
			wantPages int
		}{
			{"1", 4},
			{"2", 2},
		} {
			var gotIDs []uuid.UUID
			var cursor string
			pages := 0
			for {
				path := "/documents/client/marasi-app?limit=" + tc.limit
				if cursor != "" {
					path += "&cursor=" + url.QueryEscape(cursor)
				}
				res := requestControlAPI(server, http.MethodGet, path, "")
				if res.Code != http.StatusOK {
					t.Fatalf("limit=%s: wanted 200, got %d %s", tc.limit, res.Code, res.Body)
				}
				var page domain.DocumentListPage
				decodeResponse(t, res, &page)
				pages++
				for _, item := range page.Items {
					gotIDs = append(gotIDs, item.ID)
				}
				if page.NextCursor == nil {
					break
				}
				if len(gotIDs) > len(wantIDs) {
					t.Fatalf("limit=%s:\nwanted:\nat most %d rows\ngot:\n%d rows (%v)", tc.limit, len(wantIDs), len(gotIDs), gotIDs)
				}
				cursor = *page.NextCursor
			}
			if pages != tc.wantPages {
				t.Fatalf("limit=%s: wanted %d pages, got %d", tc.limit, tc.wantPages, pages)
			}
			if !slices.Equal(gotIDs, wantIDs) {
				t.Fatalf("limit=%s:\nwanted: %v\ngot: %v", tc.limit, wantIDs, gotIDs)
			}
		}
	})

	t.Run("should reject malformed cursors with 400 invalid_cursor and invalid query parameters with 400 bad_request", func(t *testing.T) {
		server := newDocumentServer(t)

		b64 := func(s string) string {
			return base64.RawURLEncoding.EncodeToString([]byte(s))
		}
		for _, tc := range []struct {
			name  string
			query string
		}{
			{"empty cursor", "?cursor="},
			{"non-base64 cursor", "?cursor=not-base64!!!"},
			{"non-json cursor", "?cursor=" + b64("hello")},
			{"empty json cursor", "?cursor=" + b64(`{}`)},
			{"wrong version cursor", "?cursor=" + b64(`{"v":2,"u":"2026-12-27T12:00:00.000000000Z","id":"0190f0c4-7b6e-7000-8000-000000000001"}`)},
			{"bad timestamp cursor", "?cursor=" + b64(`{"v":1,"u":"not-a-time","id":"0190f0c4-7b6e-7000-8000-000000000001"}`)},
			{"non-fixed-width timestamp cursor", "?cursor=" + b64(`{"v":1,"u":"2026-12-27T12:00:00Z","id":"0190f0c4-7b6e-7000-8000-000000000001"}`)},
			{"nil uuid cursor", "?cursor=" + b64(`{"v":1,"u":"2026-12-27T12:00:00.000000000Z","id":"00000000-0000-0000-0000-000000000000"}`)},
			{"unknown field cursor", "?cursor=" + b64(`{"v":1,"u":"2026-12-27T12:00:00.000000000Z","id":"0190f0c4-7b6e-7000-8000-000000000001","extra":1}`)},
			{"duplicate cursor param", "?cursor=abc&cursor=def"},
		} {
			res := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app"+tc.query, "")
			if res.Code != http.StatusBadRequest || res.Body.String() != "{\"error\":\"invalid_cursor\"}\n" {
				t.Errorf("%s: wanted 400 invalid_cursor, got %d %s", tc.name, res.Code, res.Body)
			}
		}

		for _, tc := range []struct {
			name string
			path string
		}{
			{"empty limit", "/documents/client/marasi-app?limit="},
			{"zero limit", "/documents/client/marasi-app?limit=0"},
			{"negative limit", "/documents/client/marasi-app?limit=-5"},
			{"limit over 500", "/documents/client/marasi-app?limit=501"},
			{"non-integer limit", "/documents/client/marasi-app?limit=abc"},
			{"float limit", "/documents/client/marasi-app?limit=1.5"},
			{"duplicate limit", "/documents/client/marasi-app?limit=1&limit=2"},
			{"empty include_body", "/documents/client/marasi-app?include_body="},
			{"yes include_body", "/documents/client/marasi-app?include_body=yes"},
			{"numeric include_body", "/documents/client/marasi-app?include_body=1"},
			{"uppercase include_body", "/documents/client/marasi-app?include_body=TRUE"},
			{"duplicate include_body", "/documents/client/marasi-app?include_body=true&include_body=false"},
			{"include_body limit over 100", "/documents/client/marasi-app?include_body=true&limit=101"},
			{"leading space kind", "/documents/client/marasi-app?kind=%20drawing"},
			{"control char kind", "/documents/client/marasi-app?kind=draw%0aing"},
			{"overlong kind", "/documents/client/marasi-app?kind=" + strings.Repeat("k", 257)},
			{"duplicate kind", "/documents/client/marasi-app?kind=a&kind=b"},
			{"malformed query escape", "/documents/client/marasi-app?limit=%ZZ"},
			{"unknown owner type", "/documents/user/alice"},
			{"invalid client owner", "/documents/client/Marasi-App"},
			{"invalid extension owner", "/documents/extension/not-a-uuid"},
		} {
			res := requestControlAPI(server, http.MethodGet, tc.path, "")
			if res.Code != http.StatusBadRequest || res.Body.String() != "{\"error\":\"bad_request\"}\n" {
				t.Errorf("%s: wanted 400 bad_request, got %d %s", tc.name, res.Code, res.Body)
			}
		}
	})
}

func TestDocumentListIncludeBody(t *testing.T) {
	t.Parallel()

	t.Run("should include bodies including JSON null when include_body=true and omit when false", func(t *testing.T) {
		server := newDocumentServer(t)

		docNull := createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"NullBody","body":null}`)
		time.Sleep(2 * time.Millisecond)
		docObj := createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"ObjBody","body":{"k":"v"}}`)

		// Explicit include_body=false omits body.
		falseRes := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app?include_body=false", "")
		if falseRes.Code != http.StatusOK {
			t.Fatalf("wanted 200, got %d %s", falseRes.Code, falseRes.Body)
		}
		var falsePage struct {
			Items []map[string]any `json:"items"`
		}
		decodeResponse(t, falseRes, &falsePage)
		for i, item := range falsePage.Items {
			if _, hasBody := item["body"]; hasBody {
				t.Fatalf("include_body=false item %d:\nwanted:\nno body key\ngot:\n%v", i, item)
			}
		}

		// include_body=true includes both bodies, including explicit "body":null.
		trueRes := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app?include_body=true", "")
		if trueRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", trueRes.Code, trueRes.Body)
		}
		var rawTruePage struct {
			Items []map[string]any `json:"items"`
		}
		decodeResponse(t, trueRes, &rawTruePage)
		if len(rawTruePage.Items) != 2 {
			t.Fatalf("\nwanted:\n2 items\ngot:\n%d", len(rawTruePage.Items))
		}
		if _, hasBody := rawTruePage.Items[1]["body"]; !hasBody {
			t.Fatalf("\nwanted:\nexplicit body key for JSON null body\ngot:\n%v", rawTruePage.Items[1])
		}

		var typedPage domain.DocumentListPage
		if err := json.Unmarshal(trueRes.Body.Bytes(), &typedPage); err != nil {
			t.Fatalf("decoding typed page: %v", err)
		}
		if typedPage.Items[0].ID != docObj.ID || string(typedPage.Items[0].Body) != `{"k":"v"}` {
			t.Fatalf("\nwanted:\nid=%s body={\"k\":\"v\"}\ngot:\n%+v", docObj.ID, typedPage.Items[0])
		}
		if typedPage.Items[1].ID != docNull.ID || string(typedPage.Items[1].Body) != "null" {
			t.Fatalf("\nwanted:\nid=%s body=null\ngot:\n%+v", docNull.ID, typedPage.Items[1])
		}
	})

	t.Run("should split include_body=true pages at 16 MiB and continue via next_cursor", func(t *testing.T) {
		server := newDocumentServer(t)

		// Create 4 documents of exact 5 MiB each (total 20 MiB > 16 MiB).
		bodies := make([]string, 4)
		docs := make([]domain.Document, 4)
		for i := range 4 {
			ch := string(rune('a' + i))
			bodies[i] = `"` + strings.Repeat(ch, (5<<20)-2) + `"`
			docs[i] = createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"Big","body":`+bodies[i]+`}`)
			time.Sleep(2 * time.Millisecond)
		}

		// Page 1 must return newest 3 items (15 MiB) and non-null next_cursor.
		p1Res := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app?include_body=true", "")
		if p1Res.Code != http.StatusOK {
			t.Fatalf("page 1: wanted 200, got %d %s", p1Res.Code, p1Res.Body)
		}
		var p1 domain.DocumentListPage
		decodeResponse(t, p1Res, &p1)
		if len(p1.Items) != 3 || p1.NextCursor == nil {
			t.Fatalf("page 1: wanted 3 items and non-null next_cursor\ngot %d items, next_cursor=%v", len(p1.Items), p1.NextCursor)
		}
		if p1.Items[0].ID != docs[3].ID || string(p1.Items[0].Body) != bodies[3] ||
			p1.Items[1].ID != docs[2].ID || string(p1.Items[1].Body) != bodies[2] ||
			p1.Items[2].ID != docs[1].ID || string(p1.Items[2].Body) != bodies[1] {
			t.Fatalf("\nwanted:\nnewest 3 documents [%s, %s, %s]\ngot:\n[%s, %s, %s]", docs[3].ID, docs[2].ID, docs[1].ID, p1.Items[0].ID, p1.Items[1].ID, p1.Items[2].ID)
		}

		// Page 2 returns the remaining 1 item (5 MiB) and null next_cursor.
		p2Res := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app?include_body=true&cursor="+url.QueryEscape(*p1.NextCursor), "")
		if p2Res.Code != http.StatusOK {
			t.Fatalf("page 2:\nwanted:\n200\ngot:\n%d %s", p2Res.Code, p2Res.Body)
		}
		var p2 domain.DocumentListPage
		decodeResponse(t, p2Res, &p2)
		if len(p2.Items) != 1 || p2.NextCursor != nil {
			t.Fatalf("page 2:\nwanted:\n1 item and nil next_cursor\ngot:\n%d items, next_cursor=%v", len(p2.Items), p2.NextCursor)
		}
		if p2.Items[0].ID != docs[0].ID || string(p2.Items[0].Body) != bodies[0] {
			t.Fatalf("\nwanted:\noldest document %s\ngot:\n%s", docs[0].ID, p2.Items[0].ID)
		}
	})

	t.Run("should fit exact 16 MiB on one page and always return at least one item if first exceeds 16 MiB", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "project.marasi")
		repo := openTestRepository(t, dbPath)
		defer repo.Close()
		server := newTestServer(&marasi.Proxy{DocumentRepo: repo}, func() {})

		// Exact 16 MiB across 4 x 4 MiB documents fits in 1 page with null next_cursor.
		body4MiB := `"` + strings.Repeat("x", (4<<20)-2) + `"`
		for range 4 {
			_ = createTestDocument(t, server, "client/marasi-app", `{"kind":"four","name":"4MiB","body":`+body4MiB+`}`)
			time.Sleep(2 * time.Millisecond)
		}
		exactRes := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app?kind=four&include_body=true", "")
		if exactRes.Code != http.StatusOK {
			t.Fatalf("exact 16 MiB: wanted 200, got %d %s", exactRes.Code, exactRes.Body)
		}
		var exactPage domain.DocumentListPage
		decodeResponse(t, exactRes, &exactPage)
		if len(exactPage.Items) != 4 || exactPage.NextCursor != nil {
			t.Fatalf("exact 16 MiB: wanted 4 items and nil next_cursor, got %d items, next=%v", len(exactPage.Items), exactPage.NextCursor)
		}

		// Oversized single item (16 MiB + 16 bytes) + older tiny item: page 1 must still return 1 item + next_cursor.
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("opening sqlite directly: %v", err)
		}
		defer rawDB.Close()
		tinyID, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		hugeID, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		hugeBody := `"` + strings.Repeat("h", (16<<20)+14) + `"` // 16 MiB + 16 bytes
		if _, err := rawDB.Exec(`
			INSERT INTO documents (id, owner_type, owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at)
			VALUES
				(?, 'client', 'marasi-app', 'huge', 'Tiny', '{"small":true}', 14, 1, 1, '2026-12-27T10:00:00.000000000Z', '2026-12-27T10:00:00.000000000Z'),
				(?, 'client', 'marasi-app', 'huge', 'Huge', ?, ?, 1, 1, '2026-12-27T11:00:00.000000000Z', '2026-12-27T11:00:00.000000000Z')`,
			tinyID.String(), hugeID.String(), hugeBody, len(hugeBody),
		); err != nil {
			t.Fatalf("inserting huge + tiny docs: %v", err)
		}

		hugeP1Res := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app?kind=huge&include_body=true", "")
		if hugeP1Res.Code != http.StatusOK {
			t.Fatalf("huge page 1: wanted 200, got %d %s", hugeP1Res.Code, hugeP1Res.Body)
		}
		var hugeP1 domain.DocumentListPage
		decodeResponse(t, hugeP1Res, &hugeP1)
		if len(hugeP1.Items) != 1 || hugeP1.Items[0].ID != hugeID || len(hugeP1.Items[0].Body) != len(hugeBody) || hugeP1.NextCursor == nil {
			t.Fatalf("huge page 1: wanted 1 oversized item + next_cursor, got %d items, next=%v", len(hugeP1.Items), hugeP1.NextCursor)
		}

		hugeP2Res := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app?kind=huge&include_body=true&cursor="+url.QueryEscape(*hugeP1.NextCursor), "")
		if hugeP2Res.Code != http.StatusOK {
			t.Fatalf("huge page 2: wanted 200, got %d %s", hugeP2Res.Code, hugeP2Res.Body)
		}
		var hugeP2 domain.DocumentListPage
		decodeResponse(t, hugeP2Res, &hugeP2)
		if len(hugeP2.Items) != 1 || hugeP2.Items[0].ID != tinyID || string(hugeP2.Items[0].Body) != `{"small":true}` || hugeP2.NextCursor != nil {
			t.Fatalf("huge page 2: wanted tiny item + nil next_cursor, got %+v", hugeP2)
		}
	})

	t.Run("should default limit to 100 when include_body=true and 200 when include_body=false", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "project.marasi")
		repo := openTestRepository(t, dbPath)
		defer repo.Close()
		server := newTestServer(&marasi.Proxy{DocumentRepo: repo}, func() {})

		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("opening sqlite directly: %v", err)
		}
		defer rawDB.Close()
		tx, err := rawDB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		for i := range 205 {
			id, err := uuid.NewV7()
			if err != nil {
				t.Fatal(err)
			}
			ts := base.Add(time.Duration(i) * time.Millisecond).Format("2006-01-02T15:04:05.000000000Z")
			if _, err := tx.Exec(`
				INSERT INTO documents (id, owner_type, owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at)
				VALUES (?, 'client', 'marasi-app', 'small', 'Doc', '{}', 2, 1, 1, ?, ?)`,
				id.String(), ts, ts,
			); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		// Default include_body=false -> 200 items + next_cursor -> 5 items + nil
		metaRes := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app", "")
		var metaPage domain.DocumentListPage
		decodeResponse(t, metaRes, &metaPage)
		if len(metaPage.Items) != 200 || metaPage.NextCursor == nil {
			t.Fatalf("default metadata limit: wanted 200 items + next_cursor, got %d items, next=%v", len(metaPage.Items), metaPage.NextCursor)
		}

		// Default include_body=true -> 100 items + next_cursor
		bodyRes := requestControlAPI(server, http.MethodGet, "/documents/client/marasi-app?include_body=true", "")
		var bodyPage domain.DocumentListPage
		decodeResponse(t, bodyRes, &bodyPage)
		if len(bodyPage.Items) != 100 || bodyPage.NextCursor == nil {
			t.Fatalf("default include_body limit: wanted 100 items + next_cursor, got %d items, next=%v", len(bodyPage.Items), bodyPage.NextCursor)
		}
	})
}

func TestDocumentBatchGet(t *testing.T) {
	t.Parallel()

	t.Run("should preserve request order, deduplicate IDs, silently omit missing and cross-owner IDs, and allow empty list", func(t *testing.T) {
		server := newDocumentServer(t)

		docA := createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"A","body":{"doc":"a"}}`)
		docB := createTestDocument(t, server, "client/marasi-app", `{"kind":"recipe","name":"B","body":{"doc":"b"}}`)
		docC := createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"C","body":null}`)
		otherClientDoc := createTestDocument(t, server, "client/other-app", `{"kind":"drawing","name":"Other","body":{"secret":true}}`)
		extOwner := uuid.New()
		extDoc := createTestDocument(t, server, "extension/"+extOwner.String(), `{"kind":"notes","name":"Ext","body":{"ext":true}}`)
		missingID := uuid.New()

		// Empty ids returns empty items array.
		emptyRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app/batch-get", `{"ids":[]}`)
		assertControlAPIResponse(t, emptyRes, http.StatusOK, "{\"items\":[]}\n")

		// Request [C, missing, A (upper), otherClient, B, C (dup), extDoc, A (lower)] -> [C, A, B].
		payload, err := json.Marshal(map[string][]string{
			"ids": {
				docC.ID.String(),
				missingID.String(),
				strings.ToUpper(docA.ID.String()),
				otherClientDoc.ID.String(),
				docB.ID.String(),
				docC.ID.String(),
				extDoc.ID.String(),
				docA.ID.String(),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		res := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app/batch-get", string(payload))
		if res.Code != http.StatusOK {
			t.Fatalf("wanted: 200\ngot: %d %s", res.Code, res.Body)
		}
		var out struct {
			Items []domain.Document `json:"items"`
		}
		decodeResponse(t, res, &out)
		if len(out.Items) != 3 {
			t.Fatalf("wanted: 3 items\ngot: %d (%s)", len(out.Items), res.Body)
		}
		if out.Items[0].ID != docC.ID || string(out.Items[0].Body) != "null" ||
			out.Items[1].ID != docA.ID || string(out.Items[1].Body) != `{"doc":"a"}` ||
			out.Items[2].ID != docB.ID || string(out.Items[2].Body) != `{"doc":"b"}` {
			t.Fatalf("\nwanted:\n[%s(null), %s({\"doc\":\"a\"}), %s({\"doc\":\"b\"})]\ngot:\n%+v", docC.ID, docA.ID, docB.ID, out.Items)
		}

		// Extension owner normalizes uppercase path UUID and returns only its own document.
		extPayload, _ := json.Marshal(map[string][]string{"ids": {docA.ID.String(), extDoc.ID.String()}})
		extRes := requestControlAPI(server, http.MethodPost, "/documents/extension/"+strings.ToUpper(extOwner.String())+"/batch-get", string(extPayload))
		if extRes.Code != http.StatusOK {
			t.Fatalf("extension batch-get:\nwanted:\n200\ngot:\n%d %s", extRes.Code, extRes.Body)
		}
		var extOut struct {
			Items []domain.Document `json:"items"`
		}
		decodeResponse(t, extRes, &extOut)
		if len(extOut.Items) != 1 || extOut.Items[0].ID != extDoc.ID || extOut.Items[0].OwnerID != extOwner.String() {
			t.Fatalf("\nwanted:\n[%s] with owner_id=%s\ngot:\n%+v", extDoc.ID, extOwner, extOut.Items)
		}

		// Reserved client/marasi is allowed on read and omits documents it does not own.
		resPayload, _ := json.Marshal(map[string][]string{"ids": {docA.ID.String()}})
		reservedRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi/batch-get", string(resPayload))
		assertControlAPIResponse(t, reservedRes, http.StatusOK, "{\"items\":[]}\n")
	})

	t.Run("should enforce 16 MiB aggregate body cap with 413 response_too_large without counting duplicates or cross-owner docs", func(t *testing.T) {
		server := newDocumentServer(t)

		body4MiB := `"` + strings.Repeat("a", (4<<20)-2) + `"`
		fourDocs := make([]domain.Document, 4)
		for i := range 4 {
			fourDocs[i] = createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"4MiB","body":`+body4MiB+`}`)
		}
		tinyDoc := createTestDocument(t, server, "client/marasi-app", `{"kind":"drawing","name":"Tiny","body":"x"}`)
		otherBig := createTestDocument(t, server, "client/other-app", `{"kind":"drawing","name":"OtherBig","body":`+body4MiB+`}`)

		// Exact 16 MiB (4 x 4 MiB) + duplicate of doc 0 + cross-owner 4 MiB doc -> succeeds with 4 items!
		okPayload, _ := json.Marshal(map[string][]string{
			"ids": {
				fourDocs[0].ID.String(),
				fourDocs[1].ID.String(),
				fourDocs[2].ID.String(),
				fourDocs[3].ID.String(),
				fourDocs[0].ID.String(),
				otherBig.ID.String(),
			},
		})
		okRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app/batch-get", string(okPayload))
		if okRes.Code != http.StatusOK {
			t.Fatalf("exact 16 MiB batch-get: wanted 200, got %d %s", okRes.Code, okRes.Body)
		}
		var okOut struct {
			Items []domain.Document `json:"items"`
		}
		decodeResponse(t, okRes, &okOut)
		if len(okOut.Items) != 4 {
			t.Fatalf("wanted 4 items, got %d", len(okOut.Items))
		}

		// Adding one tiny doc pushes aggregate over 16 MiB -> 413 response_too_large with message.
		overPayload, _ := json.Marshal(map[string][]string{
			"ids": {
				fourDocs[0].ID.String(),
				fourDocs[1].ID.String(),
				fourDocs[2].ID.String(),
				fourDocs[3].ID.String(),
				tinyDoc.ID.String(),
			},
		})
		overRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app/batch-get", string(overPayload))
		if overRes.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("over 16 MiB batch-get: wanted 413, got %d %s", overRes.Code, overRes.Body)
		}
		var refusal controlRefusalBody
		decodeResponse(t, overRes, &refusal)
		if refusal.Error != "response_too_large" || refusal.Message == "" {
			t.Fatalf("wanted response_too_large with message, got %+v", refusal)
		}
	})

	t.Run("should reject over 50 IDs, invalid UUIDs, malformed payloads, and invalid owners with 400 bad_request", func(t *testing.T) {
		server := newDocumentServer(t)

		// Exactly 50 valid UUIDs succeeds.
		fifty := make([]string, 50)
		for i := range fifty {
			fifty[i] = uuid.New().String()
		}
		fiftyPayload, _ := json.Marshal(map[string][]string{"ids": fifty})
		fiftyRes := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app/batch-get", string(fiftyPayload))
		assertControlAPIResponse(t, fiftyRes, http.StatusOK, "{\"items\":[]}\n")

		// 51 valid UUIDs (even when all identical duplicates) -> 400 bad_request.
		sameID := uuid.New().String()
		fiftyOne := make([]string, 51)
		for i := range fiftyOne {
			fiftyOne[i] = sameID
		}
		fiftyOnePayload, _ := json.Marshal(map[string][]string{"ids": fiftyOne})

		for _, tc := range []struct {
			name string
			path string
			body string
		}{
			{"51 duplicate UUIDs", "/documents/client/marasi-app/batch-get", string(fiftyOnePayload)},
			{"invalid UUID", "/documents/client/marasi-app/batch-get", `{"ids":["not-a-uuid"]}`},
			{"mixed valid and invalid UUID", "/documents/client/marasi-app/batch-get", `{"ids":["` + sameID + `","bad"]}`},
			{"missing ids field", "/documents/client/marasi-app/batch-get", `{}`},
			{"null ids field", "/documents/client/marasi-app/batch-get", `{"ids":null}`},
			{"unknown field", "/documents/client/marasi-app/batch-get", `{"ids":[],"extra":1}`},
			{"trailing JSON", "/documents/client/marasi-app/batch-get", `{"ids":[]}{}`},
			{"invalid JSON", "/documents/client/marasi-app/batch-get", `{"ids":[`},
			{"invalid owner type", "/documents/user/alice/batch-get", `{"ids":[]}`},
			{"invalid extension owner", "/documents/extension/bad/batch-get", `{"ids":[]}`},
		} {
			res := requestControlAPI(server, http.MethodPost, tc.path, tc.body)
			if res.Code != http.StatusBadRequest || res.Body.String() != "{\"error\":\"bad_request\"}\n" {
				t.Errorf("%s: wanted 400 bad_request, got %d %s", tc.name, res.Code, res.Body)
			}
		}
	})

	t.Run("should return 404 not_found when batch-getting without an open project", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{}, func() {})
		res := requestControlAPI(server, http.MethodPost, "/documents/client/marasi-app/batch-get", `{"ids":[]}`)
		assertControlAPIError(t, res, http.StatusNotFound, "not_found")
	})
}

func TestDocumentListAndBatchGetClient(t *testing.T) {
	t.Parallel()

	server := newDocumentServer(t)
	socketPath := startUnixControlServer(t, server)
	client := NewClient(socketPath)
	defer client.Close()

	ctx := context.Background()
	owner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "marasi-app"}
	otherOwner := domain.DocumentOwner{Type: domain.DocumentOwnerClient, ID: "other-app"}

	d1, err := client.CreateDocument(ctx, owner, domain.DocumentCreate{
		Kind: "drawing",
		Name: "First",
		Body: json.RawMessage(`{"n":1}`),
	})
	if err != nil {
		t.Fatalf("CreateDocument d1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	d2, err := client.CreateDocument(ctx, owner, domain.DocumentCreate{
		Kind: "recipe",
		Name: "Second",
		Body: json.RawMessage(`{"n":2}`),
	})
	if err != nil {
		t.Fatalf("CreateDocument d2: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	d3, err := client.CreateDocument(ctx, owner, domain.DocumentCreate{
		Kind: "drawing",
		Name: "Third",
		Body: json.RawMessage(`{"n":3}`),
	})
	if err != nil {
		t.Fatalf("CreateDocument d3: %v", err)
	}
	otherDoc, err := client.CreateDocument(ctx, otherOwner, domain.DocumentCreate{
		Kind: "drawing",
		Name: "Other",
		Body: json.RawMessage(`{"n":99}`),
	})
	if err != nil {
		t.Fatalf("CreateDocument otherDoc: %v", err)
	}

	// Metadata-only paginated list filtered by kind
	p1, err := client.ListDocuments(ctx, owner, domain.DocumentListQuery{
		Kind:  "drawing",
		Limit: 1,
	})
	if err != nil {
		t.Fatalf("ListDocuments p1: %v", err)
	}
	if len(p1.Items) != 1 || p1.Items[0].ID != d3.ID || len(p1.Items[0].Body) != 0 || p1.NextCursor == nil {
		t.Fatalf("\nwanted:\n[%s] without body and non-nil next_cursor\ngot:\n%+v", d3.ID, p1)
	}

	p2, err := client.ListDocuments(ctx, owner, domain.DocumentListQuery{
		Kind:   "drawing",
		Limit:  1,
		Cursor: *p1.NextCursor,
	})
	if err != nil {
		t.Fatalf("ListDocuments p2: %v", err)
	}
	if len(p2.Items) != 1 || p2.Items[0].ID != d1.ID || len(p2.Items[0].Body) != 0 || p2.NextCursor != nil {
		t.Fatalf("\nwanted:\n[%s] without body and nil next_cursor\ngot:\n%+v", d1.ID, p2)
	}

	// List with include_body=true returns bodies across all kinds
	withBodies, err := client.ListDocuments(ctx, owner, domain.DocumentListQuery{
		IncludeBody: true,
	})
	if err != nil {
		t.Fatalf("ListDocuments include_body=true: %v", err)
	}
	if len(withBodies.Items) != 3 || withBodies.NextCursor != nil ||
		withBodies.Items[0].ID != d3.ID || string(withBodies.Items[0].Body) != `{"n":3}` ||
		withBodies.Items[1].ID != d2.ID || string(withBodies.Items[1].Body) != `{"n":2}` ||
		withBodies.Items[2].ID != d1.ID || string(withBodies.Items[2].Body) != `{"n":1}` {
		t.Fatalf("\nwanted:\n[%s, %s, %s] with bodies and nil next_cursor\ngot:\n%+v", d3.ID, d2.ID, d1.ID, withBodies)
	}

	// Malformed cursor surfaces *DocumentAPIError with 400 invalid_cursor
	_, err = client.ListDocuments(ctx, owner, domain.DocumentListQuery{Cursor: "bad"})
	var apiErr *DocumentAPIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != "invalid_cursor" {
		t.Fatalf("\nwanted:\n400 invalid_cursor DocumentAPIError\ngot:\n%v", err)
	}

	// BatchGetDocuments preserves order, deduplicates, omits missing and cross-owner
	batch, err := client.BatchGetDocuments(ctx, owner, []uuid.UUID{d1.ID, uuid.New(), d3.ID, otherDoc.ID, d1.ID})
	if err != nil {
		t.Fatalf("BatchGetDocuments: %v", err)
	}
	if len(batch) != 2 || batch[0].ID != d1.ID || string(batch[0].Body) != `{"n":1}` || batch[1].ID != d3.ID || string(batch[1].Body) != `{"n":3}` {
		t.Fatalf("\nwanted:\n[%s, %s] with bodies\ngot:\n%+v", d1.ID, d3.ID, batch)
	}

	// Empty BatchGetDocuments returns empty slice without error
	emptyBatch, err := client.BatchGetDocuments(ctx, owner, nil)
	if err != nil || len(emptyBatch) != 0 {
		t.Fatalf("\nwanted:\nempty slice without error\ngot:\n%+v (err=%v)", emptyBatch, err)
	}

	// BatchGetDocuments exceeding 16 MiB surfaces 413 response_too_large *DocumentAPIError
	bigBody := json.RawMessage(`"` + strings.Repeat("z", (5<<20)-2) + `"`)
	bigIDs := make([]uuid.UUID, 4)
	for i := range 4 {
		bigDoc, err := client.CreateDocument(ctx, owner, domain.DocumentCreate{
			Kind: "big",
			Name: "Big",
			Body: bigBody,
		})
		if err != nil {
			t.Fatalf("CreateDocument big %d: %v", i, err)
		}
		bigIDs[i] = bigDoc.ID
	}
	_, err = client.BatchGetDocuments(ctx, owner, bigIDs)
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusRequestEntityTooLarge || apiErr.Code != "response_too_large" || apiErr.Message == "" {
		t.Fatalf("wanted 413 response_too_large DocumentAPIError, got %v", err)
	}
}
