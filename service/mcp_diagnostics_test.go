package service

import (
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

func TestMCPDiagnosticsTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	if err := lifecycle.proxy.WithOptions(marasi.WithTLS()); err != nil {
		t.Fatalf("creating the CA: %v", err)
	}
	pairID := uuid.Must(uuid.NewV7())
	if err := lifecycle.proxy.TrafficRepo.InsertRequest(&domain.ProxyRequest{
		ID: pairID, Scheme: "https", Method: "GET", Host: "example.test", Path: "/",
		Raw: []byte("GET / HTTP/1.1\r\nHost: example.test\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: time.Now(),
	}); err != nil {
		t.Fatalf("inserting request: %v", err)
	}
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	t.Run("should return the CA certificate", func(t *testing.T) {
		got := mcpCall[certificateBody](t, client, "certificate_get", nil)
		block, _ := pem.Decode([]byte(got.PEM))
		if block == nil {
			t.Fatalf("\nwanted:\na PEM block\ngot:\n%q", got.PEM)
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !certificate.Equal(lifecycle.proxy.Cert) {
			t.Fatalf("\nwanted:\nthe instance's CA\ngot:\n%v, %v", certificate, err)
		}
		if got.SPKIHash != lifecycle.proxy.SPKIHash || !got.NotAfter.Equal(certificate.NotAfter) {
			t.Fatalf("\nwanted:\n%s until %s\ngot:\n%+v", lifecycle.proxy.SPKIHash, certificate.NotAfter, got)
		}
	})

	t.Run("should count what the open project holds", func(t *testing.T) {
		got := mcpCall[dashboardCounts](t, client, "dashboard", map[string]any{"project_token": token})
		if got.Pairs != 1 || got.Notes != 0 || got.ProjectBytes == nil || *got.ProjectBytes == 0 {
			t.Fatalf("\nwanted:\n1 pair, no notes and a size\ngot:\n%+v", got)
		}
		client.refuse(t, "dashboard", map[string]any{"project_token": "stale.0"}, "project_changed")
	})

	t.Run("should list the background jobs and rebuild one with the project's token", func(t *testing.T) {
		names := map[domain.JobName]bool{}
		for _, job := range mcpCall[jobList](t, client, "jobs_list", nil).Items {
			names[job.Name] = true
		}
		if !names[domain.JobSitemap] || !names[domain.JobTrafficIndex] {
			t.Fatalf("\nwanted:\nsitemap and traffic_index\ngot:\n%v", names)
		}
		if rebuilt := mcpCall[job](t, client, "jobs_rebuild", map[string]any{"name": "sitemap", "project_token": token}); rebuilt.Name != domain.JobSitemap {
			t.Fatalf("\nwanted:\nsitemap\ngot:\n%+v", rebuilt)
		}
		client.refuse(t, "jobs_rebuild", map[string]any{"name": "sitemap"}, "invalid_arguments")
		client.refuse(t, "jobs_rebuild", map[string]any{"name": "sitemap", "project_token": "stale.0"}, "project_changed")
		client.refuse(t, "jobs_rebuild", map[string]any{"name": "no_such_job", "project_token": token}, "not_found")
		client.refuse(t, "jobs_list", map[string]any{"project_token": "stale.0"}, "project_changed")
	})

	t.Run("should page through the proxy logs, newest first", func(t *testing.T) {
		older := &domain.Log{ID: uuid.Must(uuid.NewV7()), Timestamp: time.Now(), Level: "INFO", Message: "older"}
		newer := &domain.Log{ID: uuid.Must(uuid.NewV7()), Timestamp: time.Now(), Level: "ERROR", Message: "newer", RequestID: &pairID,
			Context: map[string]any{"tries": 3, "nested": map[string]any{"ok": true}, "none": nil}}
		for _, entry := range []*domain.Log{older, newer} {
			if err := lifecycle.proxy.LogRepo.InsertLog(entry); err != nil {
				t.Fatalf("inserting log: %v", err)
			}
		}
		first := mcpCall[proxyLogList](t, client, "logs", map[string]any{"limit": 1})
		if len(first.Items) != 1 || first.Items[0].Message != "newer" || first.Items[0].RequestID == nil || *first.Items[0].RequestID != pairID || first.NextCursor == nil {
			t.Fatalf("\nwanted:\nnewer, and a cursor\ngot:\n%+v", first)
		}
		second := mcpCall[proxyLogList](t, client, "logs", map[string]any{"limit": 1, "cursor": first.NextCursor, "project_token": token})
		if len(second.Items) != 1 || second.Items[0].Message != "older" || second.Items[0].RequestID != nil {
			t.Fatalf("\nwanted:\nolder\ngot:\n%+v", second)
		}
		client.refuse(t, "logs", map[string]any{"limit": 501}, "bad_request")
		client.refuse(t, "logs", map[string]any{"project_token": "stale.0"}, "project_changed")
	})
}
