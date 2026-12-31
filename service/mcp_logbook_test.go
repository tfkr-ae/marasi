package service

import (
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestMCPTestCaseTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	pair := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/users?a=1&b=<2>", 200)
	proof := seedTrafficPair(t, lifecycle, "POST", "api.example.com", "/v1/orders", 201)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	t.Run("should create a test case with its evidence, and read it back", func(t *testing.T) {
		created := mcpCall[testCaseResponse](t, client, "test_case_create", map[string]any{
			"title": "IDOR on orders", "description": "Swap ids", "category": "Authorization", "tags": []string{"idor", "api"},
			"note": "Swapped <1> & <2>", "requests": []uuid.UUID{pair, proof}, "project_token": token,
		})
		client.call(t, "artifact_upload_to_test_case", map[string]any{
			"id": created.ID, "filename": "shot.png", "content": []byte("png"), "project_token": token,
		})
		got := mcpCall[testCaseDetail](t, client, "test_case_get", map[string]any{"id": created.ID, "project_token": token})
		if got.Title != "IDOR on orders" || got.Description != "Swap ids" || got.Category != "Authorization" ||
			got.Note != "Swapped <1> & <2>" || !slices.Equal(got.Tags, []string{"idor", "api"}) {
			t.Fatalf("\nwanted:\nthe fields as created\ngot:\n%+v", got)
		}
		if len(got.Items) != 2 || len(got.Artifacts) != 1 || got.Artifacts[0].Filename != "shot.png" {
			t.Fatalf("\nwanted:\n2 pairs and shot.png\ngot:\n%+v", got)
		}
	})

	t.Run("should list summaries, or full records", func(t *testing.T) {
		created := mcpCall[testCaseResponse](t, client, "test_case_create", map[string]any{
			"title": "Listed", "note": "seen", "requests": []uuid.UUID{pair}, "project_token": token,
		})
		find := func(arguments map[string]any) testCaseListItem {
			t.Helper()
			for _, item := range mcpCall[testCaseListOutput](t, client, "test_case_list", arguments).Items {
				if item.ID == created.ID {
					return item
				}
			}
			t.Fatalf("\nwanted:\n%s listed\ngot:\nnothing", created.ID)
			return testCaseListItem{}
		}
		if item := find(map[string]any{"project_token": token}); item.Title != "Listed" || item.Note != nil || item.Items != nil {
			t.Fatalf("\nwanted:\na summary\ngot:\n%+v", item)
		}
		item := find(map[string]any{"full": true})
		if item.Note == nil || *item.Note != "seen" || len(item.Items) != 1 || item.Items[0].ID != pair || item.Items[0].IDOnly || item.Artifacts == nil {
			t.Fatalf("\nwanted:\nthe full record with summary for pair %s\ngot:\n%+v", pair, item)
		}
		idsItem := find(map[string]any{"full": true, "links": "ids"})
		if idsItem.Note == nil || *idsItem.Note != "seen" || len(idsItem.Items) != 1 || idsItem.Items[0].ID != pair || !idsItem.Items[0].IDOnly || idsItem.Artifacts == nil {
			t.Fatalf("\nwanted:\nthe full record with id-only link for pair %s\ngot:\n%+v", pair, idsItem)
		}
		summaryItem := find(map[string]any{"full": true, "links": "summaries"})
		if len(summaryItem.Items) != 1 || summaryItem.Items[0].ID != pair || summaryItem.Items[0].IDOnly {
			t.Fatalf("\nwanted:\nthe full record with summary for pair %s\ngot:\n%+v", pair, summaryItem)
		}
		client.refuse(t, "test_case_list", map[string]any{"links": "ids"}, "bad_request")
		client.refuse(t, "test_case_list", map[string]any{"full": true, "links": "bogus"}, "invalid_arguments")
	})

	t.Run("should change only the fields sent", func(t *testing.T) {
		created := mcpCall[testCaseResponse](t, client, "test_case_create", map[string]any{
			"title": "Before", "category": "Session", "note": "kept", "tags": []string{"a"}, "project_token": token,
		})
		updated := mcpCall[testCaseResponse](t, client, "test_case_update", map[string]any{
			"id": created.ID, "title": "After", "category": "", "tags": []string{}, "project_token": token,
		})
		if updated.Title != "After" || updated.Category != "" || len(updated.Tags) != 0 || updated.Note != "kept" {
			t.Fatalf("\nwanted:\nAfter, no category, no tags, the note kept\ngot:\n%+v", updated)
		}
	})

	t.Run("should link and unlink a pair", func(t *testing.T) {
		created := mcpCall[testCaseResponse](t, client, "test_case_create", map[string]any{"title": "Links", "project_token": token})
		link := map[string]any{"id": created.ID, "request_id": pair, "project_token": token}
		want := testCaseTrafficResponse{TestCaseID: created.ID, ID: pair}
		if got := mcpCall[testCaseTrafficResponse](t, client, "test_case_link", link); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		client.refuse(t, "test_case_link", link, "already_linked")
		client.refuse(t, "test_case_link", changed(link, "request_id", uuid.New()), "not_found")
		client.refuse(t, "test_case_link", changed(link, "request_id", nil), "invalid_arguments")
		if got := mcpCall[testCaseTrafficResponse](t, client, "test_case_unlink", link); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		client.refuse(t, "test_case_unlink", link, "not_found")
	})

	t.Run("should delete a test case and keep its findings", func(t *testing.T) {
		created := mcpCall[testCaseResponse](t, client, "test_case_create", map[string]any{"title": "Gone", "project_token": token})
		finding := mcpCall[findingResponse](t, client, "finding_create", map[string]any{"title": "Stays", "test_case_id": created.ID, "project_token": token})
		if got := mcpCall[testCaseDeletedResponse](t, client, "test_case_delete", map[string]any{"id": created.ID, "project_token": token}); got.ID != created.ID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", created.ID, got.ID)
		}
		client.refuse(t, "test_case_get", map[string]any{"id": created.ID}, "not_found")
		if got := mcpCall[findingDetail](t, client, "finding_get", map[string]any{"id": finding.ID}); got.TestCaseID != nil {
			t.Fatalf("\nwanted:\nthe finding with no test case\ngot:\n%v", got.TestCaseID)
		}
	})

	t.Run("should list the predefined test cases", func(t *testing.T) {
		checklist := mcpCall[testCaseChecklist](t, client, "test_case_checklist", nil)
		if len(checklist.Items) == 0 || checklist.Items[0].Title == "" {
			t.Fatalf("\nwanted:\npredefined test cases\ngot:\n%+v", checklist)
		}
	})

	t.Run("should pass on refusals", func(t *testing.T) {
		create := map[string]any{"title": "Refused", "project_token": token}
		client.refuse(t, "test_case_create", changed(create, "title", ""), "invalid_test_case_request")
		client.refuse(t, "test_case_create", changed(create, "title", nil), "invalid_arguments")
		if message := client.refuse(t, "test_case_create", changed(create, "requests", []uuid.UUID{uuid.Nil}), "not_found"); message == "" {
			t.Fatal("\nwanted:\na message naming the unknown pair\ngot:\nnone")
		}
		refuseWrongProject(t, client, create, "test_case_create")
		target := map[string]any{"id": uuid.New(), "request_id": pair, "project_token": token}
		refuseWrongProject(t, client, target, "test_case_link", "test_case_unlink")
		delete(target, "request_id")
		refuseWrongProject(t, client, target, "test_case_update", "test_case_delete")
		client.refuse(t, "test_case_update", target, "not_found")
		client.refuse(t, "test_case_delete", target, "not_found")
		client.refuse(t, "test_case_list", map[string]any{"project_token": "stale.0"}, "project_changed")
		client.refuse(t, "test_case_get", changed(target, "project_token", "stale.0"), "project_changed")
	})
}

func TestMCPFindingTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	pair := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/users?a=1&b=<2>", 200)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
	testCase := createdID(t, server, "/test-case", `{"title":"Parent"}`)
	const vector = "CVSS:3.1/AV:N/AC:L/PR:L/UI:N/S:U/C:H/I:H/A:N"

	t.Run("should create a scored finding with its evidence, and read it back", func(t *testing.T) {
		created := mcpCall[findingResponse](t, client, "finding_create", map[string]any{
			"title": "Orders leak", "severity": "High", "cvss_vector": vector, "writeup": "Any <id> & more", "treatment_plan": "Check the owner",
			"test_case_id": testCase, "requests": []uuid.UUID{pair}, "project_token": token,
		})
		got := mcpCall[findingDetail](t, client, "finding_get", map[string]any{"id": created.ID, "project_token": token})
		if got.Title != "Orders leak" || got.Severity != "High" || got.CVSSVector != vector || got.CVSSScore != 8.1 ||
			got.WriteUp != "Any <id> & more" || got.TreatmentPlan != "Check the owner" || got.TestCaseID == nil || *got.TestCaseID != testCase {
			t.Fatalf("\nwanted:\nthe fields as created, scored 8.1\ngot:\n%+v", got)
		}
		if len(got.Items) != 1 || got.Items[0].ID != pair || got.Artifacts == nil {
			t.Fatalf("\nwanted:\npair %s and no artifacts\ngot:\n%+v", pair, got)
		}
	})

	t.Run("should list summaries, or full records", func(t *testing.T) {
		created := mcpCall[findingResponse](t, client, "finding_create", map[string]any{
			"title": "Listed", "writeup": "seen", "requests": []uuid.UUID{pair}, "project_token": token,
		})
		find := func(arguments map[string]any) findingListItem {
			t.Helper()
			for _, item := range mcpCall[findingListOutput](t, client, "finding_list", arguments).Items {
				if item.ID == created.ID {
					return item
				}
			}
			t.Fatalf("\nwanted:\n%s listed\ngot:\nnothing", created.ID)
			return findingListItem{}
		}
		if item := find(map[string]any{"project_token": token}); item.Title != "Listed" || item.WriteUp != nil || item.Items != nil {
			t.Fatalf("\nwanted:\na summary\ngot:\n%+v", item)
		}
		item := find(map[string]any{"full": true})
		if item.WriteUp == nil || *item.WriteUp != "seen" || len(item.Items) != 1 || item.Items[0].ID != pair || item.Items[0].IDOnly || item.Artifacts == nil {
			t.Fatalf("\nwanted:\nthe full record with summary for pair %s\ngot:\n%+v", pair, item)
		}
		idsItem := find(map[string]any{"full": true, "links": "ids"})
		if idsItem.WriteUp == nil || *idsItem.WriteUp != "seen" || len(idsItem.Items) != 1 || idsItem.Items[0].ID != pair || !idsItem.Items[0].IDOnly || idsItem.Artifacts == nil {
			t.Fatalf("\nwanted:\nthe full record with id-only link for pair %s\ngot:\n%+v", pair, idsItem)
		}
		summaryItem := find(map[string]any{"full": true, "links": "summaries"})
		if len(summaryItem.Items) != 1 || summaryItem.Items[0].ID != pair || summaryItem.Items[0].IDOnly {
			t.Fatalf("\nwanted:\nthe full record with summary for pair %s\ngot:\n%+v", pair, summaryItem)
		}
		client.refuse(t, "finding_list", map[string]any{"links": "ids"}, "bad_request")
		client.refuse(t, "finding_list", map[string]any{"full": true, "links": "bogus"}, "invalid_arguments")
	})

	t.Run("should keep, change or unlink the test case of a finding", func(t *testing.T) {
		created := mcpCall[findingResponse](t, client, "finding_create", map[string]any{"title": "Filed", "test_case_id": testCase, "project_token": token})
		kept := mcpCall[findingResponse](t, client, "finding_update", map[string]any{"id": created.ID, "title": "Renamed", "project_token": token})
		if kept.Title != "Renamed" || kept.TestCaseID == nil || *kept.TestCaseID != testCase {
			t.Fatalf("\nwanted:\nRenamed, still under %s\ngot:\n%+v", testCase, kept)
		}
		unlinked := mcpCall[findingResponse](t, client, "finding_update", map[string]any{"id": created.ID, "test_case_id": nil, "project_token": token})
		if unlinked.Title != "Renamed" || unlinked.TestCaseID != nil {
			t.Fatalf("\nwanted:\nRenamed, under no test case\ngot:\n%+v", unlinked)
		}
		linked := mcpCall[findingResponse](t, client, "finding_update", map[string]any{"id": created.ID, "test_case_id": testCase, "project_token": token})
		if linked.TestCaseID == nil || *linked.TestCaseID != testCase {
			t.Fatalf("\nwanted:\nunder %s again\ngot:\n%+v", testCase, linked)
		}
	})

	t.Run("should clear the score with an empty vector, and the severity with an empty one", func(t *testing.T) {
		created := mcpCall[findingResponse](t, client, "finding_create", map[string]any{"title": "Scored", "severity": "High", "cvss_vector": vector, "project_token": token})
		cleared := mcpCall[findingResponse](t, client, "finding_update", map[string]any{"id": created.ID, "cvss_vector": "", "severity": "", "project_token": token})
		if cleared.CVSSVector != "" || cleared.CVSSScore != 0 || cleared.Severity != "" {
			t.Fatalf("\nwanted:\nno vector, score or severity\ngot:\n%+v", cleared)
		}
	})

	t.Run("should link and unlink a pair", func(t *testing.T) {
		created := mcpCall[findingResponse](t, client, "finding_create", map[string]any{"title": "Links", "project_token": token})
		link := map[string]any{"id": created.ID, "request_id": pair, "project_token": token}
		want := findingTrafficResponse{FindingID: created.ID, ID: pair}
		if got := mcpCall[findingTrafficResponse](t, client, "finding_link", link); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		client.refuse(t, "finding_link", link, "already_linked")
		client.refuse(t, "finding_link", changed(link, "request_id", uuid.New()), "not_found")
		client.refuse(t, "finding_link", changed(link, "request_id", nil), "invalid_arguments")
		if got := mcpCall[findingTrafficResponse](t, client, "finding_unlink", link); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
		client.refuse(t, "finding_unlink", link, "not_found")
	})

	t.Run("should delete a finding", func(t *testing.T) {
		created := mcpCall[findingResponse](t, client, "finding_create", map[string]any{"title": "Gone", "project_token": token})
		if got := mcpCall[findingDeletedResponse](t, client, "finding_delete", map[string]any{"id": created.ID, "project_token": token}); got.ID != created.ID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", created.ID, got.ID)
		}
		client.refuse(t, "finding_get", map[string]any{"id": created.ID}, "not_found")
	})

	t.Run("should pass on refusals", func(t *testing.T) {
		create := map[string]any{"title": "Refused", "project_token": token}
		client.refuse(t, "finding_create", changed(create, "title", ""), "invalid_finding_request")
		client.refuse(t, "finding_create", changed(create, "severity", "Severe"), "invalid_arguments")
		client.refuse(t, "finding_create", changed(create, "cvss_vector", "AV:N"), "invalid_cvss_vector")
		client.refuse(t, "finding_create", changed(changed(create, "cvss_vector", vector), "cvss_score", 9.8), "invalid_cvss_score")
		client.refuse(t, "finding_create", changed(create, "test_case_id", uuid.New()), "not_found")
		refuseWrongProject(t, client, create, "finding_create")
		target := map[string]any{"id": uuid.New(), "request_id": pair, "project_token": token}
		refuseWrongProject(t, client, target, "finding_link", "finding_unlink")
		delete(target, "request_id")
		refuseWrongProject(t, client, target, "finding_update", "finding_delete")
		client.refuse(t, "finding_update", target, "not_found")
		client.refuse(t, "finding_delete", target, "not_found")
		client.refuse(t, "finding_list", map[string]any{"project_token": "stale.0"}, "project_changed")
		client.refuse(t, "finding_get", changed(target, "project_token", "stale.0"), "project_changed")
	})
}

// refuseWrongProject checks that each tool refuses arguments without a
// project token, and with a stale one.
func refuseWrongProject(t *testing.T, client *mcpTestClient, arguments map[string]any, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		client.refuse(t, tool, changed(arguments, "project_token", nil), "invalid_arguments")
		client.refuse(t, tool, changed(arguments, "project_token", "stale.0"), "project_changed")
	}
}
