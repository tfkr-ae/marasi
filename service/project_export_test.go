package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestProjectExport(t *testing.T) {
	t.Parallel()

	t.Run("should stream a consistent snapshot of the open WAL project and open cleanly in another instance", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, _, current := newProjectOpenServer(t)
		exportTempDir := t.TempDir()
		server.exportTempDir = exportTempDir

		// Write traffic directly into the open WAL project.
		pairID := uuid.Must(uuid.NewV7())
		if err := server.proxy.TrafficRepo.InsertRequest(&domain.ProxyRequest{
			ID: pairID, Scheme: "https", Method: "GET", Host: "example.test", Path: "/export-check",
			Raw: []byte("GET /export-check HTTP/1.1\r\nHost: example.test\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: time.Now(),
		}); err != nil {
			t.Fatalf("inserting request: %v", err)
		}
		if err := server.proxy.TrafficRepo.InsertResponse(&domain.ProxyResponse{
			ID: pairID, Status: "200 OK", StatusCode: 200, ContentType: "text/plain", Length: "2",
			Raw: []byte("HTTP/1.1 200 OK\r\n\r\nok"), Metadata: map[string]any{}, RespondedAt: time.Now(),
		}); err != nil {
			t.Fatalf("inserting response: %v", err)
		}

		// Write a project document through the control API.
		docRes := requestControlAPI(server, http.MethodPost, "/documents/client/tester", `{"kind":"note","name":"exported","body":{"ok":true}}`)
		if docRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 creating document\ngot:\n%d %s", docRes.Code, docRes.Body.String())
		}
		var createdDoc struct {
			ID string `json:"id"`
		}
		decodeResponse(t, docRes, &createdDoc)

		// Add a document attachment as well.
		attHeaders := map[string]string{"Content-Type": "application/octet-stream"}
		attRes := requestControlAPIBytes(server, http.MethodPost, "/documents/client/tester/"+createdDoc.ID+"/attachments?filename=blob.bin", []byte("secret-blob"), attHeaders)
		if attRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 creating attachment\ngot:\n%d %s", attRes.Code, attRes.Body.String())
		}
		var createdAtt struct {
			ID string `json:"id"`
		}
		decodeResponse(t, attRes, &createdAtt)

		// Confirm WAL has live frames while project remains open.
		if info, err := os.Stat(current + "-wal"); err != nil || info.Size() == 0 {
			t.Fatalf("\nwanted:\nnon-empty WAL for open project\ngot:\n%v, %v", info, err)
		}

		// Export without closing the project.
		exportRes := requestControlAPI(server, http.MethodGet, "/project/export", "")
		if exportRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", exportRes.Code, exportRes.Body.String())
		}
		if got := exportRes.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Fatalf("\nwanted:\nContent-Type application/octet-stream\ngot:\n%q", got)
		}
		if got := exportRes.Header().Get("Content-Disposition"); got != `attachment; filename="current.marasi"` {
			t.Fatalf("\nwanted:\nContent-Disposition attachment; filename=\"current.marasi\"\ngot:\n%q", got)
		}
		if got := exportRes.Header().Get("Content-Length"); got != strconv.Itoa(exportRes.Body.Len()) {
			t.Fatalf("\nwanted:\nContent-Length %d\ngot:\n%q", exportRes.Body.Len(), got)
		}
		if !bytes.HasPrefix(exportRes.Body.Bytes(), []byte("SQLite format 3\x00")) {
			t.Fatalf("\nwanted:\nSQLite header\ngot:\n%q", exportRes.Body.Bytes()[:min(16, exportRes.Body.Len())])
		}

		// Temporary snapshot directory must be clean immediately after streaming.
		if leftover := dirNames(t, exportTempDir); len(leftover) != 0 {
			t.Fatalf("\nwanted:\nno leftover temp files\ngot:\n%v", leftover)
		}

		// Original project is still open and operational.
		if lifecycle.Path() != current {
			t.Fatalf("\nwanted:\nopen project %s preserved\ngot:\n%s", current, lifecycle.Path())
		}
		statusRes := requestControlAPI(server, http.MethodGet, "/service/status", "")
		if statusRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 status\ngot:\n%d", statusRes.Code)
		}
		var status struct {
			API int `json:"api"`
		}
		decodeResponse(t, statusRes, &status)
		if status.API != 1 {
			t.Fatalf("\nwanted:\nAPILevel 1\ngot:\n%d", status.API)
		}

		// Save exported snapshot to a separate directory and open it in an independent service instance.
		otherDir := t.TempDir()
		exportedPath := canonicalProjectPath(t, filepath.Join(otherDir, "imported.marasi"))
		if err := os.WriteFile(exportedPath, exportRes.Body.Bytes(), 0o600); err != nil {
			t.Fatalf("writing exported snapshot: %v", err)
		}
		otherLifecycle, _, _ := newTestProjectLifecycle(t)
		if err := otherLifecycle.Open(context.Background(), exportedPath); err != nil {
			t.Fatalf("opening exported snapshot in separate instance: %v", err)
		}
		otherServer := NewServer(otherLifecycle.proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, otherLifecycle, func() {}, "dev", "other", exportedPath)

		// Verify traffic, document, attachment, and project_id survived intact.
		dashRes := requestControlAPI(otherServer, http.MethodGet, "/dashboard", "")
		if dashRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 dashboard\ngot:\n%d %s", dashRes.Code, dashRes.Body.String())
		}
		var dash struct {
			Pairs int `json:"pairs"`
		}
		decodeResponse(t, dashRes, &dash)
		if dash.Pairs != 1 {
			t.Fatalf("\nwanted:\n1 pair in exported snapshot\ngot:\n%d", dash.Pairs)
		}

		getDocRes := requestControlAPI(otherServer, http.MethodGet, "/documents/client/tester/"+createdDoc.ID, "")
		if getDocRes.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200 getting exported document\ngot:\n%d %s", getDocRes.Code, getDocRes.Body.String())
		}
		var exportedDoc struct {
			Name string          `json:"name"`
			Body json.RawMessage `json:"body"`
		}
		decodeResponse(t, getDocRes, &exportedDoc)
		if exportedDoc.Name != "exported" || string(exportedDoc.Body) != `{"ok":true}` {
			t.Fatalf("\nwanted:\ndocument exported {\"ok\":true}\ngot:\n%s %s", exportedDoc.Name, exportedDoc.Body)
		}

		getAttRes := requestControlAPI(otherServer, http.MethodGet, "/documents/client/tester/"+createdDoc.ID+"/attachments/"+createdAtt.ID+"/content", "")
		if getAttRes.Code != http.StatusOK || getAttRes.Body.String() != "secret-blob" {
			t.Fatalf("\nwanted:\n200 secret-blob\ngot:\n%d %q", getAttRes.Code, getAttRes.Body.String())
		}

		origProjectRepo, err := server.proxy.GetProjectRepo()
		if err != nil {
			t.Fatalf("getting original project repo: %v", err)
		}
		otherProjectRepo, err := otherServer.proxy.GetProjectRepo()
		if err != nil {
			t.Fatalf("getting exported project repo: %v", err)
		}
		origID, err := origProjectRepo.GetProjectID()
		if err != nil {
			t.Fatalf("reading original project id: %v", err)
		}
		exportedID, err := otherProjectRepo.GetProjectID()
		if err != nil {
			t.Fatalf("reading exported project id: %v", err)
		}
		if origID != exportedID {
			t.Fatalf("\nwanted:\nexported project_id %s\ngot:\n%s", origID, exportedID)
		}
	})

	t.Run("should clean up temporary snapshot file on client write failure", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)
		exportTempDir := t.TempDir()
		server.exportTempDir = exportTempDir

		req := httptest.NewRequest(http.MethodGet, "/project/export", nil)
		writer := &failingResponseWriter{header: make(http.Header), failAfter: 64}
		server.ServeHTTP(writer, req)

		if !writer.failed {
			t.Fatal("\nwanted:\nresponse writer to hit simulated disconnect\ngot:\ncompleted without error")
		}
		if leftover := dirNames(t, exportTempDir); len(leftover) != 0 {
			t.Fatalf("\nwanted:\ntemp snapshot deleted after write error\ngot:\n%v", leftover)
		}
	})

	t.Run("should produce valid snapshots during concurrent WAL writes", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)
		exportTempDir := t.TempDir()
		server.exportTempDir = exportTempDir

		stopWrites := make(chan struct{})
		var writerWG sync.WaitGroup
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			for i := 0; ; i++ {
				select {
				case <-stopWrites:
					return
				default:
				}
				res := requestControlAPI(server, http.MethodPost, "/documents/client/tester", `{"kind":"note","name":"doc-`+strconv.Itoa(i)+`","body":{"n":`+strconv.Itoa(i)+`}}`)
				if res.Code != http.StatusOK {
					return
				}
			}
		}()

		for i := range 3 {
			exportRes := requestControlAPI(server, http.MethodGet, "/project/export", "")
			if exportRes.Code != http.StatusOK {
				close(stopWrites)
				writerWG.Wait()
				t.Fatalf("\nwanted:\n200 on export %d\ngot:\n%d %s", i, exportRes.Code, exportRes.Body.String())
			}
			snapshotPath := filepath.Join(t.TempDir(), "snap.marasi")
			if err := os.WriteFile(snapshotPath, exportRes.Body.Bytes(), 0o600); err != nil {
				close(stopWrites)
				writerWG.Wait()
				t.Fatal(err)
			}
			repo := openTestRepository(t, snapshotPath)
			if _, err := repo.GetProjectID(); err != nil {
				repo.Close()
				close(stopWrites)
				writerWG.Wait()
				t.Fatalf("export %d invalid project id: %v", i, err)
			}
			if err := repo.Close(); err != nil {
				close(stopWrites)
				writerWG.Wait()
				t.Fatalf("closing snapshot %d: %v", i, err)
			}
		}

		close(stopWrites)
		writerWG.Wait()
		if leftover := dirNames(t, exportTempDir); len(leftover) != 0 {
			t.Fatalf("\nwanted:\nno leftover temp files\ngot:\n%v", leftover)
		}
	})

	t.Run("should reject non-GET methods with 405 and Allow GET", func(t *testing.T) {
		t.Parallel()
		server, _, _, _ := newProjectOpenServer(t)

		res := requestControlAPI(server, http.MethodPost, "/project/export", "")
		if res.Code != http.StatusMethodNotAllowed || res.Header().Get("Allow") != http.MethodGet {
			t.Fatalf("\nwanted:\n405 Allow: GET\ngot:\n%d Allow: %q", res.Code, res.Header().Get("Allow"))
		}
	})

	t.Run("should be admitted on the project gate", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		nextProject := canonicalProjectPath(t, filepath.Join(dir, "next.marasi"))

		// Hold one admitted work item so Open pauses new admissions.
		release, _, err := lifecycle.Admit(context.Background())
		if err != nil {
			t.Fatalf("admitting blocker: %v", err)
		}
		openDone := make(chan error, 1)
		go func() {
			openDone <- lifecycle.Open(context.Background(), nextProject)
		}()
		waitForProjectPause(t, lifecycle)

		// GET /project/export with a cancelled context should fail at admission rather than running un-admitted.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		req := httptest.NewRequest(http.MethodGet, "/project/export", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			release()
			<-openDone
			t.Fatal("\nwanted:\nadmission to block while project switch is pending\ngot:\n200 OK")
		}

		release()
		if err := <-openDone; err != nil {
			t.Fatalf("finishing project open: %v", err)
		}

		// Once switched, export streams next.marasi.
		res := requestControlAPI(server, http.MethodGet, "/project/export", "")
		if res.Code != http.StatusOK || res.Header().Get("Content-Disposition") != `attachment; filename="next.marasi"` {
			t.Fatalf("\nwanted:\n200 attachment; filename=\"next.marasi\"\ngot:\n%d %q", res.Code, res.Header().Get("Content-Disposition"))
		}
	})
}

type failingResponseWriter struct {
	header    http.Header
	status    int
	written   int
	failAfter int
	failed    bool
}

func (w *failingResponseWriter) Header() http.Header { return w.header }

func (w *failingResponseWriter) WriteHeader(code int) { w.status = code }

func (w *failingResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	remaining := w.failAfter - w.written
	if remaining <= 0 {
		w.failed = true
		return 0, errors.New("client disconnected")
	}
	if len(p) > remaining {
		w.written += remaining
		w.failed = true
		return remaining, errors.New("client disconnected")
	}
	w.written += len(p)
	return len(p), nil
}
