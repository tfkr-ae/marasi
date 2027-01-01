package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
	"github.com/tfkr-ae/marasi/domain"
)

// Realistic worst-case values drawn from break-ui's catalog: diacritics,
// hyphens, apostrophes, CJK, RTL Arabic, Vietnamese, ZWJ emoji, unbreakable
// URLs, literal HTML/SQL strings, multiline text, and binary NUL bytes.
const (
	worstLongName      = "Aleksandra Wiśniewska-Kowalczyk"
	worstApostrophe    = "Seán O'Brien-Ó Súilleabháin"
	worstVietnamese    = "Đặng Thị Ngọc Hân"
	worstCJK           = "王秀英"
	worstRTL           = "نور الهدى عبد الرحمن"
	worstEmoji         = "🦊 Fox"
	worstZWJEmoji      = "\U0001F469\U0001F3FD\u200D\U0001F4BB Priya"
	worstPadded        = "  Sam   Lee "
	worstHost          = "sub.department.region.northwind-industries-holdings.example.com"
	worstPath          = "/workspaces/acme/projects/q3-launch/docs/9f8e7d6c5b4a?tab=comments&filter=unresolved&q=%27%3B%20DROP%20TABLE%20request%3B--"
	worstFilename      = "Q3 Board Deck — FINAL (revised) v12 [approved by legal].pdf"
	worstInjection     = `<script>alert(1)</script> &amp; **bold** '; DROP TABLE request;--`
	worstMultilineNote = "Line one\nLine two\n" + worstRTL + " / " + worstVietnamese + " / " + worstZWJEmoji
)

func assertHealthyUpgradedDB(t *testing.T, conn *DB, dir string) {
	t.Helper()

	var integrity string
	if err := conn.Reader().Get(&integrity, `PRAGMA integrity_check`); err != nil {
		t.Fatalf("PRAGMA integrity_check: %v", err)
	}
	if integrity != "ok" {
		t.Fatalf("\nwanted:\nintegrity_check ok\ngot:\n%s", integrity)
	}

	var fkViolations int
	if err := conn.Reader().Get(&fkViolations, `SELECT COUNT(*) FROM pragma_foreign_key_check`); err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	if fkViolations != 0 {
		t.Fatalf("\nwanted:\n0 foreign key violations\ngot:\n%d", fkViolations)
	}

	leftovers, err := filepath.Glob(filepath.Join(dir, ".marasi-upgrade-*"))
	if err != nil {
		t.Fatalf("globbing upgrade dirs: %v", err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("\nwanted:\nno leftover upgrade backup dirs\ngot:\n%v", leftovers)
	}
}

func TestMigrationTimeTravel(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("should upgrade an empty v1 project including an empty app table to HEAD", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "v1-empty.marasi")
		raw := openProjectAtVersion(t, path, 1)
		// Clear the seeded app row to exercise missing singleton-row paths (00012, 00047).
		if _, err := raw.Exec(`DELETE FROM app`); err != nil {
			raw.Close()
			t.Fatalf("deleting app row: %v", err)
		}
		if err := raw.Close(); err != nil {
			t.Fatalf("closing v1 empty db: %v", err)
		}

		backedUp := 0
		conn, err := New(path, logger, WithMigrationBackup(func() { backedUp++ }))
		if err != nil {
			t.Fatalf("upgrading empty v1 project: %v", err)
		}
		defer conn.Close()

		if backedUp != 1 {
			t.Fatalf("\nwanted:\n1 pre-upgrade backup\ngot:\n%d", backedUp)
		}
		assertHealthyUpgradedDB(t, conn, dir)

		repo := NewProxyRepo(conn)
		defer repo.Close()
		projectID, err := repo.GetProjectID()
		if err != nil || projectID == uuid.Nil {
			t.Fatalf("\nwanted:\nminted non-nil project_id\ngot:\n%v err=%v", projectID, err)
		}
	})

	t.Run("should upgrade a worst-case v1 project all the way to HEAD preserving data", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "v1-worst.marasi")
		raw := openProjectAtVersion(t, path, 1)

		// Custom non-ASCII app.filters exercises 00012_client_settings.go migration.
		customFilters := `["application/x-custom","text/` + worstCJK + `"]`
		if _, err := raw.Exec(`UPDATE app SET filters = ?`, customFilters); err != nil {
			raw.Close()
			t.Fatalf("updating app.filters: %v", err)
		}

		reqIDBase64 := uuid.Must(uuid.NewV7())
		reqIDPlain := uuid.Must(uuid.NewV7())
		reqIDBinary := uuid.Must(uuid.NewV7())
		reqIDEmptyMeta := uuid.Must(uuid.NewV7())

		rawBase64Req := []byte("GET " + worstPath + " HTTP/1.1\r\nHost: " + worstHost + "\r\nX-User: " + worstLongName + "\r\n\r\n")
		rawBase64Res := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + worstRTL)
		rawBinaryReq := []byte("POST /upload HTTP/1.1\r\nHost: example.test\r\n\r\n\x00\xff\xfeBIN\x00" + worstEmoji)
		epochTime := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
		tzOffsetTime := "2025-12-31T23:30:00-08:00"

		type seedReq struct {
			id          uuid.UUID
			scheme      string
			method      string
			host        string
			path        string
			reqRaw      string
			status      string
			statusCode  int
			resRaw      sql.NullString
			contentType string
			length      string
			metadata    sql.NullString
			requestedAt any
			respondedAt any
		}
		seeds := []seedReq{
			{
				id:          reqIDBase64,
				scheme:      "https",
				method:      "GET",
				host:        worstHost,
				path:        worstPath,
				reqRaw:      base64.StdEncoding.EncodeToString(rawBase64Req),
				status:      "200 OK",
				statusCode:  200,
				resRaw:      sql.NullString{String: base64.StdEncoding.EncodeToString(rawBase64Res), Valid: true},
				contentType: "text/plain; charset=utf-8",
				length:      "12345678",
				metadata:    sql.NullString{String: `{"has_note":true,"prettified-request":"old","author":"` + worstApostrophe + `"}`, Valid: true},
				requestedAt: epochTime,
				respondedAt: epochTime.Add(50 * time.Millisecond),
			},
			{
				// Non-base64 plain text + malformed JSON metadata + NULL response_raw/responded_at + empty length.
				id:          reqIDPlain,
				scheme:      "http",
				method:      "POST",
				host:        "a.test",
				path:        "/" + worstCJK + "/" + worstVietnamese,
				reqRaw:      "NOT!VALID!BASE64 " + worstInjection,
				status:      "N/A",
				statusCode:  -1,
				resRaw:      sql.NullString{Valid: false},
				contentType: "",
				length:      "",
				metadata:    sql.NullString{String: `not-json "prettified-request"`, Valid: true},
				requestedAt: tzOffsetTime,
				respondedAt: nil,
			},
			{
				// Binary NUL bytes encoded in base64 + 0 status code.
				id:          reqIDBinary,
				scheme:      "https",
				method:      "PUT",
				host:        "example.org",
				path:        "/bin",
				reqRaw:      base64.StdEncoding.EncodeToString(rawBinaryReq),
				status:      "0",
				statusCode:  0,
				resRaw:      sql.NullString{String: "", Valid: true},
				contentType: "application/octet-stream",
				length:      "0",
				metadata:    sql.NullString{String: `{}`, Valid: true},
				requestedAt: time.Now().UTC(),
				respondedAt: time.Now().UTC(),
			},
			{
				// NULL metadata edge case.
				id:          reqIDEmptyMeta,
				scheme:      "https",
				method:      "DELETE",
				host:        "example.com",
				path:        "/",
				reqRaw:      "DELETE / HTTP/1.1\r\n\r\n",
				status:      "404 Not Found",
				statusCode:  404,
				resRaw:      sql.NullString{String: "HTTP/1.1 404 Not Found\r\n\r\n", Valid: true},
				contentType: "text/html",
				length:      "26",
				metadata:    sql.NullString{Valid: false},
				requestedAt: time.Now().UTC(),
				respondedAt: time.Now().UTC(),
			},
		}
		for _, s := range seeds {
			if _, err := raw.Exec(
				`INSERT INTO request (id, scheme, method, host, path, request_raw, status, status_code, response_raw, content_type, length, metadata, requested_at, responded_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				s.id, s.scheme, s.method, s.host, s.path, s.reqRaw, s.status, s.statusCode, s.resRaw, s.contentType, s.length, s.metadata, s.requestedAt, s.respondedAt,
			); err != nil {
				raw.Close()
				t.Fatalf("inserting v1 request %s: %v", s.id, err)
			}
		}

		// Notes: multiline Unicode/emoji, empty string, and literal injection text.
		// (reqIDPlain intentionally keeps malformed JSON metadata so 00042/00056 exercise it.)
		for _, note := range []struct {
			id   uuid.UUID
			text string
		}{
			{reqIDBase64, worstMultilineNote},
			{reqIDEmptyMeta, ""},
			{reqIDBinary, worstInjection},
		} {
			if _, err := raw.Exec(`INSERT INTO notes (request_id, note) VALUES (?, ?)`, note.id, note.text); err != nil {
				raw.Close()
				t.Fatalf("inserting v1 note: %v", err)
			}
		}

		// Two launchpads with identical names (break-ui collection edge case) and links.
		lp1 := uuid.Must(uuid.NewV7())
		lp2 := uuid.Must(uuid.NewV7())
		for _, lp := range []struct {
			id   uuid.UUID
			name string
			desc string
		}{
			{lp1, worstLongName, worstInjection},
			{lp2, worstLongName, worstPadded},
		} {
			if _, err := raw.Exec(`INSERT INTO launchpad (id, name, description) VALUES (?, ?, ?)`, lp.id, lp.name, lp.desc); err != nil {
				raw.Close()
				t.Fatalf("inserting v1 launchpad: %v", err)
			}
		}
		for _, reqID := range []uuid.UUID{reqIDBase64, reqIDPlain, reqIDBinary} {
			if _, err := raw.Exec(`INSERT INTO launchpad_request (request_id, launchpad_id) VALUES (?, ?)`, reqID, lp1); err != nil {
				raw.Close()
				t.Fatalf("linking v1 launchpad_request: %v", err)
			}
		}

		// Legacy single-file extension + logs at every severity level (including one tied to legacy extension, cleaned up in 00050).
		legacyExtID := uuid.Must(uuid.NewV7())
		if _, err := raw.Exec(
			`INSERT INTO extensions (id, name, source_url, author, lua_content, update_at, enabled, description, settings)
			 VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?)`,
			legacyExtID, "legacy-"+worstCJK, "https://example.test/ext.lua", worstLongName, "return {}", time.Now().UTC(), worstMultilineNote, `{"k":"v"}`,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v1 legacy extension: %v", err)
		}
		for i, level := range []string{"DEBUG", "INFO", "WARN", "ERROR", "FATAL"} {
			var reqFK any
			var extFK any
			if i%2 == 0 {
				reqFK = reqIDBase64
			}
			if i == 1 {
				extFK = legacyExtID
			}
			if _, err := raw.Exec(
				`INSERT INTO logs (id, level, message, context, request_id, extension_id) VALUES (?, ?, ?, ?, ?, ?)`,
				uuid.Must(uuid.NewV7()), level, worstInjection+" "+level, `{"who":"`+worstZWJEmoji+`"}`, reqFK, extFK,
			); err != nil {
				raw.Close()
				t.Fatalf("inserting v1 log %s: %v", level, err)
			}
		}

		// Waypoint with long host.
		if _, err := raw.Exec(`INSERT INTO waypoint (hostname, override) VALUES (?, ?)`, worstHost, "127.0.0.1:8443"); err != nil {
			raw.Close()
			t.Fatalf("inserting v1 waypoint: %v", err)
		}

		if err := raw.Close(); err != nil {
			t.Fatalf("closing v1 worst db: %v", err)
		}

		conn, err := New(path, logger)
		if err != nil {
			t.Fatalf("upgrading worst-case v1 project to HEAD: %v", err)
		}
		defer conn.Close()
		assertHealthyUpgradedDB(t, conn, dir)

		repo := NewProxyRepo(conn)
		defer repo.Close()

		// Verify base64 & binary request_raw survived 00002 + 00044 rebuilds verbatim.
		gotBase64, err := repo.GetRequestResponseRow(reqIDBase64)
		if err != nil {
			t.Fatalf("GetRequestResponseRow(base64): %v", err)
		}
		if !bytes.Equal([]byte(gotBase64.Request.Raw), rawBase64Req) {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", rawBase64Req, gotBase64.Request.Raw)
		}
		if !bytes.Equal([]byte(gotBase64.Response.Raw), rawBase64Res) {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", rawBase64Res, gotBase64.Response.Raw)
		}
		gotBinary, err := repo.GetRequestResponseRow(reqIDBinary)
		if err != nil {
			t.Fatalf("GetRequestResponseRow(binary): %v", err)
		}
		if !bytes.Equal([]byte(gotBinary.Request.Raw), rawBinaryReq) {
			t.Fatalf("\nwanted:\nbinary payload %x\ngot:\n%x", rawBinaryReq, []byte(gotBinary.Request.Raw))
		}

		// Verify note survived intact.
		gotNote, err := repo.GetNote(reqIDBase64)
		if err != nil || gotNote != worstMultilineNote {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q err=%v", worstMultilineNote, gotNote, err)
		}

		// Verify custom app.filters moved to client_setting in 00012.
		var movedFilters string
		if err := conn.Reader().Get(&movedFilters, `SELECT value FROM client_setting WHERE client = 'marasi' AND key = 'legacy.content_type_exclusion'`); err != nil || movedFilters != customFilters {
			t.Fatalf("\nwanted:\nclient_setting %s\ngot:\n%q err=%v", customFilters, movedFilters, err)
		}

		// Verify launchpads and backfilled fractional positions survived 00025 + 00043.
		var lpCount int
		if err := conn.Reader().Get(&lpCount, `SELECT COUNT(*) FROM launchpad_request WHERE launchpad_id = ? AND position <> ''`, lp1); err != nil || lpCount != 3 {
			t.Fatalf("\nwanted:\n3 ordered launchpad_request rows\ngot:\n%d err=%v", lpCount, err)
		}

		// Verify legacy v1 waypoint migrated into hosts text in 00057.
		gotWaypointText, err := repo.GetWaypointText()
		wantWaypointText := "127.0.0.1:8443 " + worstHost
		if err != nil || gotWaypointText != wantWaypointText {
			t.Fatalf("\nwanted:\nmigrated waypoint text %q\ngot:\n%q err=%v", wantWaypointText, gotWaypointText, err)
		}

		// Reopening the upgraded project must be a no-op with zero backups and zero migrations.
		if err := repo.Close(); err != nil {
			t.Fatalf("closing repo: %v", err)
		}
		reopenBackedUp := 0
		var reopenSteps []MigrationStep
		conn2, err := New(path, logger,
			WithMigrationBackup(func() { reopenBackedUp++ }),
			WithMigrationProgress(func(step MigrationStep) { reopenSteps = append(reopenSteps, step) }),
		)
		if err != nil {
			t.Fatalf("reopening upgraded v1 project: %v", err)
		}
		defer conn2.Close()
		if reopenBackedUp != 0 || len(reopenSteps) != 0 {
			t.Fatalf("\nwanted:\n0 backups and 0 steps on reopen\ngot:\nbackups=%d steps=%v", reopenBackedUp, reopenSteps)
		}
	})

	t.Run("should upgrade a worst-case v25 project with Armory, WebSockets, and reporting data to HEAD", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "v25-worst.marasi")
		raw := openProjectAtVersion(t, path, 25)

		reqID := uuid.Must(uuid.NewV7())
		if _, err := raw.Exec(
			`INSERT INTO request (id, scheme, method, host, path, request_raw, status, status_code, response_raw, content_type, length, metadata, requested_at)
			 VALUES (?, 'https', 'GET', ?, ?, ?, '101 Switching Protocols', 101, ?, '', '0', '{}', ?)`,
			reqID, worstHost, worstPath, []byte("GET /ws HTTP/1.1\r\n\r\n"), []byte("HTTP/1.1 101 Switching Protocols\r\n\r\n"), time.Now().UTC(),
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v25 request: %v", err)
		}

		// WebSocket connection + text, empty, and binary-NUL messages.
		wsConnID := uuid.Must(uuid.NewV7())
		if _, err := raw.Exec(
			`INSERT INTO websocket_connections (id, request_id, state, transport, host, path, started_at, close_reason)
			 VALUES (?, ?, 'closed', 'wss', ?, ?, ?, ?)`,
			wsConnID, reqID, worstHost, worstPath, time.Now().UTC(), worstRTL,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v25 ws conn: %v", err)
		}
		for _, msg := range []struct {
			dir        string
			opcode     int
			frameCount int
			compressed int
			payload    []byte
			binary     int
		}{
			{"client", 1, 1, 0, []byte(worstMultilineNote), 0},
			{"server", 2, 3, 1, []byte{0x00, 0x01, 0xff, 0xfe, 0x00}, 1},
			{"client", 1, 1, 0, []byte{}, 0},
		} {
			if _, err := raw.Exec(
				`INSERT INTO websocket_messages (id, connection_id, direction, opcode, frame_count, compressed, payload, is_binary, created_at, metadata)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '{}')`,
				uuid.Must(uuid.NewV7()), wsConnID, msg.dir, msg.opcode, msg.frameCount, msg.compressed, msg.payload, msg.binary, time.Now().UTC(),
			); err != nil {
				raw.Close()
				t.Fatalf("inserting v25 ws message: %v", err)
			}
		}

		// Armory template + runs covering every status and attack type at v25 (exercises 00037 armory_run rebuild!).
		tplID := uuid.Must(uuid.NewV7())
		if _, err := raw.Exec(
			`INSERT INTO armory_template (id, name, description, raw_template) VALUES (?, ?, ?, ?)`,
			tplID, worstLongName, worstMultilineNote, "GET /§payload§ HTTP/1.1\r\nHost: "+worstHost+"\r\n\r\n",
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v25 armory_template: %v", err)
		}
		statuses := []string{"draft", "in_progress", "complete", "failed", "cancelled"}
		attacks := []string{"harpoon", "broadside", "tandem", "maelstrom"}
		for i, st := range statuses {
			runID := uuid.Must(uuid.NewV7())
			if _, err := raw.Exec(
				`INSERT INTO armory_run (id, template_id, template_snapshot, use_https, wordlists, status, attack_type, max_concurrent)
				 VALUES (?, ?, ?, 1, '["w1"]', ?, ?, ?)`,
				runID, tplID, "GET /§x§ HTTP/1.1", st, attacks[i%len(attacks)], i+1,
			); err != nil {
				raw.Close()
				t.Fatalf("inserting v25 armory_run %s: %v", st, err)
			}
			if i == 0 {
				if _, err := raw.Exec(`INSERT INTO armory_entry (run_id, request_id) VALUES (?, ?)`, runID, reqID); err != nil {
					raw.Close()
					t.Fatalf("inserting v25 armory_entry: %v", err)
				}
			}
		}

		// Reporting: test_case, finding, artifact with worst-case filename + binary data.
		tcID := uuid.Must(uuid.NewV7())
		findingID := uuid.Must(uuid.NewV7())
		artifactID := uuid.Must(uuid.NewV7())
		artifactBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR" + worstCJK)
		if _, err := raw.Exec(
			`INSERT INTO test_cases (id, title, description, category, tags, note) VALUES (?, ?, ?, ?, ?, ?)`,
			tcID, worstApostrophe, worstMultilineNote, "auth", "a,b,c", worstInjection,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v25 test_case: %v", err)
		}
		if _, err := raw.Exec(
			`INSERT INTO findings (id, test_case_id, title, cvss_vector, cvss_score, severity, writeup, treatment_plan)
			 VALUES (?, ?, ?, 'CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H', 9.8, 'critical', ?, ?)`,
			findingID, tcID, worstVietnamese+" — "+worstInjection, worstMultilineNote, worstRTL,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v25 finding: %v", err)
		}
		if _, err := raw.Exec(
			`INSERT INTO artifacts (id, finding_id, filename, mime_type, data, size_bytes) VALUES (?, ?, ?, 'application/pdf', ?, ?)`,
			artifactID, findingID, worstFilename, artifactBytes, len(artifactBytes),
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v25 artifact: %v", err)
		}
		if _, err := raw.Exec(`INSERT INTO pair_highlight (request_id, highlight) VALUES (?, 8)`, reqID); err != nil {
			raw.Close()
			t.Fatalf("inserting v25 highlight: %v", err)
		}

		if err := raw.Close(); err != nil {
			t.Fatalf("closing v25 db: %v", err)
		}

		conn, err := New(path, logger)
		if err != nil {
			t.Fatalf("upgrading v25 worst-case project to HEAD: %v", err)
		}
		defer conn.Close()
		assertHealthyUpgradedDB(t, conn, dir)

		var runCount, entryCount, wsMsgCount int
		if err := conn.Reader().Get(&runCount, `SELECT COUNT(*) FROM armory_run`); err != nil || runCount != len(statuses) {
			t.Fatalf("\nwanted:\n%d armory runs\ngot:\n%d err=%v", len(statuses), runCount, err)
		}
		if err := conn.Reader().Get(&entryCount, `SELECT COUNT(*) FROM armory_entry`); err != nil || entryCount != 1 {
			t.Fatalf("\nwanted:\n1 armory_entry surviving 00037 rebuild\ngot:\n%d err=%v", entryCount, err)
		}
		if err := conn.Reader().Get(&wsMsgCount, `SELECT COUNT(*) FROM websocket_messages WHERE connection_id = ?`, wsConnID); err != nil || wsMsgCount != 3 {
			t.Fatalf("\nwanted:\n3 ws messages\ngot:\n%d err=%v", wsMsgCount, err)
		}
		var gotFilename string
		var gotArtifact []byte
		if err := conn.Reader().QueryRow(`SELECT filename, data FROM artifacts WHERE id = ?`, artifactID).Scan(&gotFilename, &gotArtifact); err != nil {
			t.Fatalf("reading upgraded artifact: %v", err)
		}
		if gotFilename != worstFilename || !bytes.Equal(gotArtifact, artifactBytes) {
			t.Fatalf("\nwanted:\nartifact %q (%x)\ngot:\n%q (%x)", worstFilename, artifactBytes, gotFilename, gotArtifact)
		}
	})

	t.Run("should upgrade a worst-case v40 project across table rebuilds (00042, 00044, 00049-00051) to HEAD", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "v40-worst.marasi")
		raw := openProjectAtVersion(t, path, 40)

		reqID := uuid.Must(uuid.NewV7())
		if _, err := raw.Exec(
			`INSERT INTO request (id, scheme, method, host, path, request_raw, status, status_code, response_raw, metadata, requested_at)
			 VALUES (?, 'https', 'POST', ?, ?, ?, '200 OK', 200, ?, ?, ?)`,
			reqID, worstHost, "/grpc.Service/Call", []byte("raw"), []byte("res"),
			`{"prettified-request":"stale","prettified-response":"stale","has_note":true}`, time.Now().UTC(),
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v40 request: %v", err)
		}
		// Incomplete prettified_move job + pair_prettified row (exercising 00042).
		if _, err := raw.Exec(`INSERT INTO pair_prettified (request_id, request, response) VALUES (?, 'p', 'r')`, reqID); err != nil {
			raw.Close()
			t.Fatalf("inserting v40 pair_prettified: %v", err)
		}
		if _, err := raw.Exec(`INSERT INTO background_job (name, version, complete, done, total) VALUES ('prettified_move', 1, 0, 0, 1)`); err != nil {
			raw.Close()
			t.Fatalf("inserting v40 prettified_move job: %v", err)
		}
		// Stream message + protobuf schema.
		if _, err := raw.Exec(
			`INSERT INTO stream_messages (id, request_id, direction, framing, flags, payload, compressed, created_at, metadata)
			 VALUES (?, ?, 'client', 'grpc', 0, ?, 0, ?, '{}')`,
			uuid.Must(uuid.NewV7()), reqID, []byte{0x08, 0x96, 0x01, 0x00}, time.Now().UTC(),
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v40 stream_message: %v", err)
		}
		if _, err := raw.Exec(
			`INSERT INTO proto_schema (name, kind, origin, descriptor_set, added_at) VALUES (?, 'reflection', ?, ?, ?)`,
			worstFilename, "https://"+worstHost, []byte{0x0a, 0x00, 0xff}, time.Now().UTC(),
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v40 proto_schema: %v", err)
		}
		// Scope rules for all 3 owners including 'extension' (migrated to 'rig' in 00051).
		for _, owner := range []string{"project", "global", "extension"} {
			if _, err := raw.Exec(
				`INSERT INTO scope_rule (action, scheme, host, path, enabled, note, owner, owner_id) VALUES ('include', 'https', ?, ?, 1, ?, ?, ?)`,
				`^`+worstHost+`$`, `/.*`, worstMultilineNote, owner, owner+"-id",
			); err != nil {
				raw.Close()
				t.Fatalf("inserting v40 scope_rule %s: %v", owner, err)
			}
		}

		if err := raw.Close(); err != nil {
			t.Fatalf("closing v40 db: %v", err)
		}

		conn, err := New(path, logger)
		if err != nil {
			t.Fatalf("upgrading v40 worst-case project to HEAD: %v", err)
		}
		defer conn.Close()
		assertHealthyUpgradedDB(t, conn, dir)

		var rigScopeCount int
		if err := conn.Reader().Get(&rigScopeCount, `SELECT COUNT(*) FROM scope_rule WHERE owner = 'rig' AND owner_id = 'extension-id'`); err != nil || rigScopeCount != 1 {
			t.Fatalf("\nwanted:\n1 scope_rule migrated to owner='rig'\ngot:\n%d err=%v", rigScopeCount, err)
		}
		var streamCount int
		if err := conn.Reader().Get(&streamCount, `SELECT COUNT(*) FROM stream_messages WHERE request_id = ?`, reqID); err != nil || streamCount != 1 {
			t.Fatalf("\nwanted:\n1 stream_message surviving request rebuild\ngot:\n%d err=%v", streamCount, err)
		}
	})

	t.Run("should upgrade a worst-case v50 project with installed and dormant rigs, documents, and binary attachments to HEAD", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "v50-worst.marasi")
		raw := openProjectAtVersion(t, path, 50)

		now := time.Now().UTC().Truncate(time.Second)
		installedID := uuid.Must(uuid.NewV7())
		removedID := uuid.Must(uuid.NewV7())
		for _, ext := range []struct {
			id    uuid.UUID
			pkgID string
			name  string
			state string
		}{
			{installedID, "tfkr/worst-rig", worstLongName, "installed"},
			{removedID, "tfkr/dormant-rig", worstZWJEmoji, "removed"},
		} {
			if _, err := raw.Exec(
				`INSERT INTO extensions (id, package_id, name, version, author, description, manifest_json, index_json, hooks_lua, routes_lua, enabled, state, installed_at, update_at)
				 VALUES (?, ?, ?, '1.0.0', ?, ?, '{}', '{}', '', '', 1, ?, ?, ?)`,
				ext.id, ext.pkgID, ext.name, worstApostrophe, worstMultilineNote, ext.state, now, now,
			); err != nil {
				raw.Close()
				t.Fatalf("inserting v50 extension %s: %v", ext.pkgID, err)
			}
		}
		assetPayload := []byte{0x00, 0xde, 0xad, 0xbe, 0xef, 0x00}
		if _, err := raw.Exec(
			`INSERT INTO extension_files (extension_id, path, kind, content, mime_type, size_bytes) VALUES (?, ?, 'asset', ?, 'application/octet-stream', ?)`,
			installedID, "assets/"+worstFilename, assetPayload, len(assetPayload),
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v50 extension_files: %v", err)
		}
		docID := uuid.Must(uuid.NewV7())
		if _, err := raw.Exec(
			`INSERT INTO documents (id, owner_type, owner_id, kind, name, body, body_size, revision, data_version, created_at, updated_at)
			 VALUES (?, 'extension', ?, 'note', ?, '{"msg":"ok"}', 12, 1, 1, ?, ?)`,
			docID.String(), installedID.String(), worstFilename, now, now,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v50 document: %v", err)
		}
		attID := uuid.Must(uuid.NewV7())
		if _, err := raw.Exec(
			`INSERT INTO document_attachments (id, document_id, filename, mime_type, data, size_bytes, created_at)
			 VALUES (?, ?, ?, 'application/octet-stream', ?, ?, ?)`,
			attID.String(), docID.String(), worstFilename, assetPayload, len(assetPayload), now,
		); err != nil {
			raw.Close()
			t.Fatalf("inserting v50 document_attachment: %v", err)
		}

		if err := raw.Close(); err != nil {
			t.Fatalf("closing v50 db: %v", err)
		}

		conn, err := New(path, logger)
		if err != nil {
			t.Fatalf("upgrading v50 worst-case project to HEAD: %v", err)
		}
		defer conn.Close()
		assertHealthyUpgradedDB(t, conn, dir)

		repo := NewProxyRepo(conn)
		defer repo.Close()
		doc, err := repo.GetDocument(domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: installedID.String()}, docID)
		if err != nil || doc.OwnerType != "rig" || doc.Name != worstFilename {
			t.Fatalf("\nwanted:\nmigrated rig document %q\ngot:\ndoc=%+v err=%v", worstFilename, doc, err)
		}
		att, err := repo.GetDocumentAttachment(domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: installedID.String()}, docID, attID)
		if err != nil || !bytes.Equal(att.Data, assetPayload) {
			t.Fatalf("\nwanted:\nattachment payload %x\ngot:\natt=%+v err=%v", assetPayload, att, err)
		}
	})
}

func TestMigrationBackupRestoreAndFKCheck(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("should restore exact pre-upgrade project when a later migration fails mid-upgrade", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "mid-fail.marasi")
		meta, err := embeddedMigrationMeta()
		if err != nil {
			t.Fatalf("reading migration meta: %v", err)
		}

		// Create a project at HEAD with real user data.
		initial, err := New(path, logger)
		if err != nil {
			t.Fatalf("creating initial project: %v", err)
		}
		reqID := uuid.Must(uuid.NewV7())
		if _, err := initial.Writer().Exec(
			`INSERT INTO request (id, scheme, method, host, path, request_raw, requested_at) VALUES (?, 'https', 'GET', 'example.test', '/keep', ?, ?)`,
			reqID, []byte("GET /keep HTTP/1.1\r\n\r\n"), time.Now().UTC(),
		); err != nil {
			initial.Close()
			t.Fatalf("inserting request: %v", err)
		}
		if err := initial.Close(); err != nil {
			t.Fatalf("closing initial project: %v", err)
		}

		// Inject two extra migrations: first commits a destructive schema/data change,
		// second fails. Without pre-upgrade backup+restore the DB would stay mutated at latest+1.
		sentinel := errors.New("simulated failure on second step")
		extra := []*goose.Migration{
			goose.NewGoMigration(meta.latestVersion+1, &goose.GoFunc{
				RunTx: func(ctx context.Context, tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE request SET path = '/corrupted-by-partial-upgrade' WHERE id = ?`, reqID)
					return err
				},
			}, nil),
			goose.NewGoMigration(meta.latestVersion+2, &goose.GoFunc{
				RunTx: func(ctx context.Context, tx *sql.Tx) error {
					return sentinel
				},
			}, nil),
		}

		backedUp := 0
		_, err = New(path, logger,
			WithMigrationBackup(func() { backedUp++ }),
			func(s *newSettings) { s.extraGoMigrations = extra },
		)
		if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "restored to pre-upgrade state") {
			t.Fatalf("\nwanted:\nerror wrapping sentinel and noting restore\ngot:\n%v", err)
		}
		if backedUp != 1 {
			t.Fatalf("\nwanted:\n1 backup callback\ngot:\n%d", backedUp)
		}

		// Reopen with normal New: version and data must match exact pre-upgrade state.
		reopened, err := New(path, logger)
		if err != nil {
			t.Fatalf("reopening restored project: %v", err)
		}
		defer reopened.Close()
		assertHealthyUpgradedDB(t, reopened, dir)

		var gotPath string
		if err := reopened.Reader().Get(&gotPath, `SELECT path FROM request WHERE id = ?`, reqID); err != nil || gotPath != "/keep" {
			t.Fatalf("\nwanted:\nrestored path /keep\ngot:\n%q err=%v", gotPath, err)
		}
		var maxVersion int64
		if err := reopened.Reader().Get(&maxVersion, `SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`); err != nil || maxVersion != meta.latestVersion {
			t.Fatalf("\nwanted:\nversion %d\ngot:\n%d err=%v", meta.latestVersion, maxVersion, err)
		}
	})

	t.Run("should fail and restore when post-migration foreign_key_check finds a violation", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "fk-fail.marasi")
		meta, err := embeddedMigrationMeta()
		if err != nil {
			t.Fatalf("reading migration meta: %v", err)
		}

		initial, err := New(path, logger)
		if err != nil {
			t.Fatalf("creating initial project: %v", err)
		}
		reqID := uuid.Must(uuid.NewV7())
		if _, err := initial.Writer().Exec(
			`INSERT INTO request (id, scheme, method, host, path, request_raw, requested_at) VALUES (?, 'https', 'GET', 'example.test', '/before-fk-fail', ?, ?)`,
			reqID, []byte("GET /before-fk-fail HTTP/1.1\r\n\r\n"), time.Now().UTC(),
		); err != nil {
			initial.Close()
			t.Fatalf("inserting request: %v", err)
		}
		// Seed a broken foreign key with foreign_keys disabled (simulating a
		// broken table-rebuild or pre-existing FK corruption).
		if _, err := initial.Writer().Exec(`PRAGMA foreign_keys = OFF; INSERT INTO notes (request_id, note) VALUES ('nonexistent-request-id', 'orphan'); PRAGMA foreign_keys = ON;`); err != nil {
			initial.Close()
			t.Fatalf("seeding orphan note: %v", err)
		}
		if err := initial.Close(); err != nil {
			t.Fatalf("closing initial project: %v", err)
		}

		// Pending migration commits a change; post-migration PRAGMA foreign_key_check
		// must reject the upgrade and restore the pre-upgrade state.
		extra := []*goose.Migration{
			goose.NewGoMigration(meta.latestVersion+1, &goose.GoFunc{
				RunTx: func(ctx context.Context, tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE request SET path = '/mutated-before-fk-check' WHERE id = ?`, reqID)
					return err
				},
			}, nil),
		}

		_, err = New(path, logger, func(s *newSettings) { s.extraGoMigrations = extra })
		if err == nil || !strings.Contains(err.Error(), "foreign key check failed") || !strings.Contains(err.Error(), "restored to pre-upgrade state") {
			t.Fatalf("\nwanted:\nforeign key check error mentioning restore\ngot:\n%v", err)
		}

		// Open cleanly (no pending migrations) and verify the mutation was rolled back.
		reopened, err := New(path, logger)
		if err != nil {
			t.Fatalf("reopening after fk restore: %v", err)
		}
		defer reopened.Close()

		var gotPath string
		if err := reopened.Reader().Get(&gotPath, `SELECT path FROM request WHERE id = ?`, reqID); err != nil || gotPath != "/before-fk-fail" {
			t.Fatalf("\nwanted:\nrestored path /before-fk-fail\ngot:\n%q err=%v", gotPath, err)
		}
		var maxVersion int64
		if err := reopened.Reader().Get(&maxVersion, `SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`); err != nil || maxVersion != meta.latestVersion {
			t.Fatalf("\nwanted:\nrestored version %d\ngot:\n%d err=%v", meta.latestVersion, maxVersion, err)
		}
		leftovers, _ := filepath.Glob(filepath.Join(dir, ".marasi-upgrade-*"))
		if len(leftovers) != 0 {
			t.Fatalf("\nwanted:\nno leftover upgrade dirs\ngot:\n%v", leftovers)
		}
	})

	t.Run("should not fire migration backup callback for brand-new or already up-to-date projects", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "fresh.marasi")

		backedUp := 0
		conn, err := New(path, logger, WithMigrationBackup(func() { backedUp++ }))
		if err != nil {
			t.Fatalf("creating fresh project: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("closing fresh project: %v", err)
		}
		if backedUp != 0 {
			t.Fatalf("\nwanted:\n0 backups on fresh project\ngot:\n%d", backedUp)
		}

		conn2, err := New(path, logger, WithMigrationBackup(func() { backedUp++ }))
		if err != nil {
			t.Fatalf("reopening up-to-date project: %v", err)
		}
		defer conn2.Close()
		if backedUp != 0 {
			t.Fatalf("\nwanted:\n0 backups on up-to-date project\ngot:\n%d", backedUp)
		}
	})
}
