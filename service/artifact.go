package service

import (
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

const maxArtifactSize = domain.MaxArtifactSize

type artifactResponse struct {
	ID         uuid.UUID  `json:"id"`
	Filename   string     `json:"filename"`
	MimeType   string     `json:"mime_type"`
	Size       int64      `json:"size"`
	TestCaseID *uuid.UUID `json:"test_case_id"`
	FindingID  *uuid.UUID `json:"finding_id"`
	CreatedAt  time.Time  `json:"created_at"`
}

// artifactListResponse is the body of GET /artifact.
type artifactListResponse struct {
	Items []artifactResponse `json:"items"`
}

// artifactDeletedResponse is the body of DELETE /artifact/{id}.
type artifactDeletedResponse struct {
	ID uuid.UUID `json:"id"`
}

// artifactListInput is the input of GET /artifact.
type artifactListInput struct {
	optionalProjectToken
}

var _ = declareTool(routeTool[artifactListInput, artifactListResponse](toolSpec{
	name:   "artifact_list",
	route:  "GET /artifact",
	effect: toolReads,
	description: `List artifacts: the evidence files, such as screenshots, attached to findings and test cases in the open project, newest first. ` +
		`Each has its filename, MIME type, size and the test case or finding it belongs to; read the file itself with artifact_download.`,
}))

// testCaseArtifactInput is the path, query and body of POST /test-case/{id}/artifact.
type testCaseArtifactInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the test case to attach the file to, from test_case_list"`
	uploadInput
	requiredProjectToken
}

var _ = declareTool(routeTool[testCaseArtifactInput, artifactResponse](toolSpec{
	name:   "artifact_upload_to_test_case",
	route:  "POST /test-case/{id}/artifact",
	effect: toolChanges,
	description: `Upload an evidence file, such as a screenshot or a proof of concept, and attach it to a test case as an artifact. At most 20 MiB. ` +
		`An artifact cannot be edited or moved: to replace one, upload again and remove the old one with artifact_delete. For a finding use artifact_upload_to_finding.`,
}))

// findingArtifactInput is the path, query and body of POST /finding/{id}/artifact.
type findingArtifactInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the finding to attach the file to, from finding_list"`
	uploadInput
	requiredProjectToken
}

var _ = declareTool(routeTool[findingArtifactInput, artifactResponse](toolSpec{
	name:   "artifact_upload_to_finding",
	route:  "POST /finding/{id}/artifact",
	effect: toolChanges,
	description: `Upload an evidence file, such as a screenshot or a proof of concept, and attach it to a finding as an artifact. At most 20 MiB. ` +
		`An artifact cannot be edited or moved: to replace one, upload again and remove the old one with artifact_delete. For a test case use artifact_upload_to_test_case.`,
}))

// artifactGetInput is the path of GET /artifact/{id}.
type artifactGetInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the artifact, from artifact_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[artifactGetInput, artifactResponse](toolSpec{
	name:   "artifact_get",
	route:  "GET /artifact/{id}",
	effect: toolReads,
	description: `Artifact metadata: the filename, MIME type, size and parent test case or finding of one evidence file. ` +
		`It does not hold the file; use artifact_download for that.`,
}))

// artifactDownloadInput is the path of GET /artifact/{id}/content.
type artifactDownloadInput struct {
	artifactGetInput
	saveToInput
}

var _ = declareTool(downloadTool[artifactDownloadInput](toolSpec{
	name:  "artifact_download",
	route: "GET /artifact/{id}/content",
	description: `Download an artifact, the evidence file attached to a finding or test case. ` +
		`Returns the file in base64, or with save_to writes it to a path on the instance machine and returns the path and size. ` +
		`Use save_to for a large file, or one you only need on disk.`,
}, "artifact"))

// artifactDeleteInput is the path of DELETE /artifact/{id}.
type artifactDeleteInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the artifact, from artifact_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[artifactDeleteInput, artifactDeletedResponse](toolSpec{
	name:        "artifact_delete",
	route:       "DELETE /artifact/{id}",
	effect:      toolDestroys,
	description: `Delete an artifact, an evidence file attached to a finding or test case, for good. The finding or test case stays. Download it first if a copy is needed.`,
}))

func addArtifactRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /artifact", func(w http.ResponseWriter, r *http.Request) {
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		artifacts, err := repo.ListArtifacts()
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		items := make([]artifactResponse, 0, len(artifacts))
		for _, artifact := range artifacts {
			items = append(items, artifactResponseFromDomain(artifact))
		}
		writeJSON(w, r, http.StatusOK, artifactListResponse{Items: items})
	})
	mux.HandleFunc("POST /test-case/{id}/artifact", artifactUploadHandler(proxy, events, "test-case"))
	mux.HandleFunc("POST /finding/{id}/artifact", artifactUploadHandler(proxy, events, "finding"))

	mux.HandleFunc("GET /artifact/{id}", func(w http.ResponseWriter, r *http.Request) {
		artifact, ok := getArtifact(w, r, proxy)
		if !ok {
			return
		}
		writeJSON(w, r, http.StatusOK, artifactResponseFromDomain(artifact))
	})

	mux.HandleFunc("GET /artifact/{id}/content", func(w http.ResponseWriter, r *http.Request) {
		artifact, ok := getArtifact(w, r, proxy)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", artifact.MimeType)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": artifact.Filename}))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(artifact.Data)
	})

	mux.HandleFunc("DELETE /artifact/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetArtifact(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.DeleteArtifact(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := artifactDeletedResponse{ID: id}
		events.publish("artifact.deleted", response)
		writeJSON(w, r, http.StatusOK, response)
	})
}

func artifactUploadHandler(proxy *marasi.Proxy, events *eventBroadcaster, parent string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		parentID, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		filename := r.URL.Query().Get("filename")
		if filename == "" {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if parent == "test-case" {
			_, err = repo.GetTestCase(parentID)
		} else {
			_, err = repo.GetFinding(parentID)
		}
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, maxArtifactSize+1))
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		if len(data) > maxArtifactSize {
			writeErrorCode(w, r, http.StatusBadRequest, "too_large")
			return
		}
		id, err := uuid.NewV7()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		mimeType := r.Header.Get("Content-Type")
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		artifact := &domain.Artifact{
			ArtifactMetadata: &domain.ArtifactMetadata{ID: id, Filename: filename, MimeType: mimeType, Size: int64(len(data))},
			Data:             data,
		}
		if parent == "test-case" {
			artifact.TestCaseID = &parentID
		} else {
			artifact.FindingID = &parentID
		}
		if err := repo.SaveArtifact(artifact); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		artifact, err = repo.GetArtifact(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := artifactResponseFromDomain(artifact)
		events.publish("artifact.created", response)
		writeJSON(w, r, http.StatusOK, response)
	}
}

func artifactResponseFromDomain(artifact *domain.Artifact) artifactResponse {
	return artifactResponse{
		ID: artifact.ID, Filename: artifact.Filename, MimeType: artifact.MimeType, Size: artifact.Size,
		TestCaseID: artifact.TestCaseID, FindingID: artifact.FindingID, CreatedAt: artifact.CreatedAt,
	}
}

// artifactResponses lists the artifacts of one record, whose id is testCaseID
// or findingID.
func artifactResponses(artifacts []*domain.ArtifactMetadata, testCaseID, findingID *uuid.UUID) []artifactResponse {
	items := make([]artifactResponse, 0, len(artifacts))
	for _, artifact := range artifacts {
		items = append(items, artifactResponse{
			ID: artifact.ID, Filename: artifact.Filename, MimeType: artifact.MimeType, Size: artifact.Size,
			TestCaseID: testCaseID, FindingID: findingID, CreatedAt: artifact.CreatedAt,
		})
	}
	return items
}

func getArtifact(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy) (*domain.Artifact, bool) {
	id, ok := parsePathID(w, r, "id")
	if !ok {
		return nil, false
	}
	repo, err := proxy.GetReportingRepo()
	if err != nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return nil, false
	}
	artifact, err := repo.GetArtifact(id)
	if err != nil {
		writeRepositoryError(w, r, err)
		return nil, false
	}
	return artifact, true
}
