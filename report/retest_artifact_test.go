package report

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestDefaultTemplate_FindingRetestsAndArtifactResolution(t *testing.T) {
	t.Parallel()

	t.Run("should render Retests with WebSocket and Streamed Pair appendices and omit Retests when empty", func(t *testing.T) {
		repo := setupTestDB(t)
		gen, err := NewGenerator(repo, WithConfigDir(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}

		// Create a WebSocket upgrade pair and a streamed pair linked only to a retest.
		wsReqID := testRequest(t, repo, map[string]any{"protocol": "websocket"})
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID: wsReqID, Status: "101 Switching Protocols", StatusCode: 101,
			Raw:      []byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n"),
			Metadata: map[string]any{"protocol": "websocket"}, RespondedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		wsConnID := uuid.New()
		if err := repo.InsertConnection(&domain.WebSocketConnection{
			ID: wsConnID, RequestID: wsReqID, State: "closed", Transport: "wss", Host: "api.example.test", Path: "/ws",
			StartedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID: uuid.New(), ConnectionID: wsConnID, RequestID: wsReqID, Direction: "client", Opcode: 1,
			Payload: []byte("retest-ws-frame"), CreatedAt: time.Now().UTC(), Metadata: map[string]any{},
		}); err != nil {
			t.Fatal(err)
		}

		now := time.Date(2026, 12, 20, 14, 30, 0, 0, time.UTC)
		streamReqID, _ := insertTestStreamedPair(t, repo, now)

		findingWithRetestID, _ := uuid.NewV7()
		findingWithoutRetestID, _ := uuid.NewV7()
		retestID, _ := uuid.NewV7()

		payload := &domain.ReportPayload{
			Metadata: domain.ReportMetadata{
				Title: "Retest Report", Client: "Acme", Type: "Web", Start: time.Now(), End: time.Now(), CreatedAt: time.Now(),
			},
			Findings: []*domain.Finding{
				{
					ID: findingWithRetestID, Title: "Finding With Retest", Severity: "High", CVSSScore: 8.1,
					WriteUp: "Initial discovery", TreatmentPlan: "Validate ownership",
					Retests: []*domain.Retest{
						{
							ID: retestID, FindingID: findingWithRetestID, Status: domain.RetestStatusFixed,
							Note:     "Confirmed patched in retest",
							TestedAt: time.Date(2026, 12, 20, 14, 30, 0, 0, time.UTC),
							Requests: []uuid.UUID{wsReqID, streamReqID},
						},
					},
				},
				{
					ID: findingWithoutRetestID, Title: "Finding Without Retest", Severity: "Low", CVSSScore: 2.0,
					WriteUp: "Low issue", TreatmentPlan: "Tighten header",
				},
			},
		}

		outBytes, err := gen.Execute([]byte(defaultTemplate), payload)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		out := string(outBytes)

		// Retests section appears exactly once (for the finding that has retests, omitted for the other).
		if got := strings.Count(out, "### Retests"); got != 1 {
			t.Fatalf("\nwanted:\n1 ### Retests section\ngot:\n%d\n%s", got, out)
		}
		for _, want := range []string{
			"#### Retest 1",
			"2026-12-20 14:30:00 UTC",
			"| Fixed |",
			"Confirmed patched in retest",
			"#appendix-finding-1-retest-1-request-1",
			`<a id="appendix-finding-1-retest-1-request-1"></a>`,
			"## Finding 1 - Retest 1 - Request 1",
			"retest-ws-frame",
			"#stream-appendix-finding-1-retest-1-request-2",
			`<a id="stream-appendix-finding-1-retest-1-request-2"></a>`,
			"## Finding 1 - Retest 1 - Request 2",
			"\\x00\\xFF",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("\nwanted output to contain:\n%s\ngot:\n%s", want, out)
			}
		}
	})

	t.Run("should resolve record-scoped artifact:<id> references safely while keeping Artifacts section intact", func(t *testing.T) {
		repo := setupTestDB(t)
		gen, err := NewGenerator(repo, WithConfigDir(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}

		findingA, _ := uuid.NewV7()
		findingB, _ := uuid.NewV7()
		tcID, _ := uuid.NewV7()
		if err := repo.SaveFinding(&domain.Finding{ID: findingA, Title: "Finding A", Severity: "High"}); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveFinding(&domain.Finding{ID: findingB, Title: "Finding B", Severity: "Low"}); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveTestCase(&domain.TestCase{ID: tcID, Title: "TC 1"}); err != nil {
			t.Fatal(err)
		}

		imgBytes := []byte("\x89PNG\r\n\x1a\nfake-png")
		imgID, _ := uuid.NewV7()
		pdfID, _ := uuid.NewV7()
		foreignImgID, _ := uuid.NewV7()
		tcImgID, _ := uuid.NewV7()
		missingID := uuid.New()

		for _, art := range []*domain.Artifact{
			{ArtifactMetadata: &domain.ArtifactMetadata{ID: imgID, Filename: "proof.png", MimeType: "image/png", Size: int64(len(imgBytes))}, FindingID: &findingA, Data: imgBytes},
			{ArtifactMetadata: &domain.ArtifactMetadata{ID: pdfID, Filename: "trace.pdf", MimeType: "application/pdf", Size: 4}, FindingID: &findingA, Data: []byte("%PDF")},
			{ArtifactMetadata: &domain.ArtifactMetadata{ID: foreignImgID, Filename: "secret.png", MimeType: "image/png", Size: 6}, FindingID: &findingB, Data: []byte("SECRET")},
			{ArtifactMetadata: &domain.ArtifactMetadata{ID: tcImgID, Filename: "tc.png", MimeType: "image/png", Size: 5}, TestCaseID: &tcID, Data: []byte("TCPNG")},
		} {
			if err := repo.SaveArtifact(art); err != nil {
				t.Fatal(err)
			}
		}

		findingAStored, err := repo.GetFinding(findingA)
		if err != nil {
			t.Fatal(err)
		}
		tcStored, err := repo.GetTestCase(tcID)
		if err != nil {
			t.Fatal(err)
		}

		findingAStored.WriteUp = "See screenshot: ![Proof](artifact:" + imgID.String() + ")\n" +
			"Attached log: [Full Trace](artifact:" + pdfID.String() + ")\n" +
			"Foreign: ![Foreign](artifact:" + foreignImgID.String() + ")\n" +
			"Deleted: ![Gone](artifact:" + missingID.String() + ")\n" +
			"Inline code stays literal: `![Code](artifact:" + imgID.String() + ")`\n" +
			"```markdown\n![Fenced](artifact:" + imgID.String() + ")\n```"
		findingAStored.TreatmentPlan = "Check [trace.pdf](artifact:" + pdfID.String() + ")"
		findingAStored.Retests = []*domain.Retest{
			{
				ID: uuid.New(), FindingID: findingA, Status: domain.RetestStatusFixed,
				Note:     "Retest shot: ![After Fix](artifact:" + imgID.String() + ")",
				TestedAt: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC),
			},
		}
		tcStored.Note = "TC evidence: ![TC Shot](artifact:" + tcImgID.String() + ")"

		payload := &domain.ReportPayload{
			Metadata: domain.ReportMetadata{
				Title: "Artifact Refs", Client: "Acme", Type: "Web", Start: time.Now(), End: time.Now(), CreatedAt: time.Now(),
			},
			Findings:  []*domain.Finding{findingAStored},
			TestCases: []*domain.TestCase{tcStored},
		}

		outBytes, err := gen.Execute([]byte(defaultTemplate), payload)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		out := string(outBytes)

		wantImgURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imgBytes)
		wantTCURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("TCPNG"))
		foreignURI := base64.StdEncoding.EncodeToString([]byte("SECRET"))

		for _, want := range []string{
			"![Proof](" + wantImgURI + ")",
			"Full Trace (trace.pdf)",
			"[Missing artifact: Foreign]",
			"[Missing artifact: Gone]",
			"`![Code](artifact:" + imgID.String() + ")`",
			"![Fenced](artifact:" + imgID.String() + ")",
			"Check trace.pdf",
			"![After Fix](" + wantImgURI + ")",
			"![TC Shot](" + wantTCURI + ")",
			"### Artifacts",
			`alt="proof.png"`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("\nwanted output to contain:\n%s\ngot:\n%s", want, out)
			}
		}
		if strings.Contains(out, foreignURI) {
			t.Fatalf("\nwanted:\nforeign artifact bytes NOT leaked\ngot:\nfound foreign base64 in report")
		}
	})
}
