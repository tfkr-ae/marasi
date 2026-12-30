package extensions

import (
	"fmt"
	"math"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// LogbookProvider supplies reporting repository access for Test cases and
// Findings in the Routes VM.
type LogbookProvider interface {
	GetReportingRepo() (domain.ReportingRepository, error)
}

// LogbookEventObserver receives notifications when Lua logbook mutations
// succeed so the service can publish control API SSE events.
type LogbookEventObserver interface {
	OnTestCaseCreated(tc *domain.TestCase, requests []uuid.UUID)
	OnTestCaseUpdated(tc *domain.TestCase)
	OnTestCaseDeleted(id uuid.UUID)
	OnTestCaseLinked(testCaseID, requestID uuid.UUID)
	OnTestCaseUnlinked(testCaseID, requestID uuid.UUID)
	OnFindingCreated(f *domain.Finding, requests []uuid.UUID)
	OnFindingUpdated(f *domain.Finding)
	OnFindingDeleted(id uuid.UUID)
	OnFindingLinked(findingID, requestID uuid.UUID)
	OnFindingUnlinked(findingID, requestID uuid.UUID)
	OnFindingRetestCreated(retest *domain.Retest, requests []uuid.UUID)
	OnFindingRetestUpdated(retest *domain.Retest)
	OnFindingRetestDeleted(findingID, retestID uuid.UUID)
	OnFindingRetestLinked(findingID, retestID, requestID uuid.UUID)
	OnFindingRetestUnlinked(findingID, retestID, requestID uuid.UUID)
	OnArtifactCreated(artifact *domain.Artifact)
	OnArtifactDeleted(id uuid.UUID)
}

type logbookHandle struct {
	proxy ProxyService
}

func resolveReportingRepo(l *lua.State, proxy ProxyService) domain.ReportingRepository {
	provider, ok := proxy.(LogbookProvider)
	if !ok || provider == nil {
		lua.Errorf(l, "logbook repository is unavailable")
		return nil
	}
	repo, err := provider.GetReportingRepo()
	if err != nil {
		lua.Errorf(l, "%s", fmt.Sprintf("getting reporting repo: %s", err.Error()))
		return nil
	}
	return repo
}

func pushArtifactMetadataArray(l *lua.State, artifacts []*domain.ArtifactMetadata) {
	l.CreateTable(len(artifacts), 0)
	for i, a := range artifacts {
		l.CreateTable(0, 5)
		l.PushString(a.ID.String())
		l.SetField(-2, "id")
		l.PushString(a.Filename)
		l.SetField(-2, "filename")
		l.PushString(a.MimeType)
		l.SetField(-2, "mime_type")
		l.PushNumber(float64(a.Size))
		l.SetField(-2, "size")
		l.PushString(a.CreatedAt.UTC().Format(time.RFC3339Nano))
		l.SetField(-2, "created_at")
		l.RawSetInt(-2, i+1)
	}
}

func pushArtifactTable(l *lua.State, a *domain.Artifact, includeData bool) {
	fields := 7
	if includeData {
		fields = 8
	}
	l.CreateTable(0, fields)
	l.PushString(a.ID.String())
	l.SetField(-2, "id")
	l.PushString(a.Filename)
	l.SetField(-2, "filename")
	l.PushString(a.MimeType)
	l.SetField(-2, "mime_type")
	l.PushNumber(float64(a.Size))
	l.SetField(-2, "size")
	if a.TestCaseID != nil {
		l.PushString(a.TestCaseID.String())
	} else {
		l.PushNil()
	}
	l.SetField(-2, "test_case_id")
	if a.FindingID != nil {
		l.PushString(a.FindingID.String())
	} else {
		l.PushNil()
	}
	l.SetField(-2, "finding_id")
	l.PushString(a.CreatedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "created_at")
	if includeData {
		l.PushString(string(a.Data))
		l.SetField(-2, "data")
	}
}

func pushFindingRetestTable(l *lua.State, retest *domain.Retest, members []*domain.RequestResponseSummary, includeItems bool) {
	fields := 6
	if includeItems {
		fields = 7
	}
	l.CreateTable(0, fields)
	l.PushString(retest.ID.String())
	l.SetField(-2, "id")
	l.PushString(retest.FindingID.String())
	l.SetField(-2, "finding_id")
	l.PushString(string(retest.Status))
	l.SetField(-2, "status")
	l.PushString(retest.Note)
	l.SetField(-2, "note")
	l.PushString(retest.TestedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "tested_at")
	l.PushString(retest.CreatedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "created_at")
	if includeItems {
		l.CreateTable(len(members), 0)
		for i, m := range members {
			pushTrafficSummaryTable(l, m)
			l.RawSetInt(-2, i+1)
		}
		l.SetField(-2, "items")
	}
}

func pushTestCaseTable(l *lua.State, tc *domain.TestCase, members []*domain.RequestResponseSummary, includeDetail bool) {
	l.CreateTable(0, 9)
	l.PushString(tc.ID.String())
	l.SetField(-2, "id")
	l.PushString(tc.Title)
	l.SetField(-2, "title")
	l.PushString(tc.Description)
	l.SetField(-2, "description")
	l.PushString(tc.Category)
	l.SetField(-2, "category")
	l.CreateTable(len(tc.Tags), 0)
	for i, tag := range tc.Tags {
		l.PushString(tag)
		l.RawSetInt(-2, i+1)
	}
	l.SetField(-2, "tags")
	l.PushString(tc.Note)
	l.SetField(-2, "note")
	l.PushString(tc.CreatedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "created_at")

	if includeDetail {
		l.CreateTable(len(members), 0)
		for i, m := range members {
			pushTrafficSummaryTable(l, m)
			l.RawSetInt(-2, i+1)
		}
		l.SetField(-2, "items")
		pushArtifactMetadataArray(l, tc.Artifacts)
		l.SetField(-2, "artifacts")
	}
}

func pushFindingTable(l *lua.State, f *domain.Finding, members []*domain.RequestResponseSummary, retestMembers map[uuid.UUID][]*domain.RequestResponseSummary, includeDetail bool) {
	l.CreateTable(0, 12)
	l.PushString(f.ID.String())
	l.SetField(-2, "id")
	if f.TestCaseID != nil {
		l.PushString(f.TestCaseID.String())
	} else {
		l.PushNil()
	}
	l.SetField(-2, "test_case_id")
	l.PushString(f.Title)
	l.SetField(-2, "title")
	l.PushString(f.Severity)
	l.SetField(-2, "severity")
	l.PushString(f.CVSSVector)
	l.SetField(-2, "cvss_vector")
	l.PushNumber(f.CVSSScore)
	l.SetField(-2, "cvss_score")
	l.PushString(f.WriteUp)
	l.SetField(-2, "writeup")
	l.PushString(f.TreatmentPlan)
	l.SetField(-2, "treatment_plan")
	l.PushString(f.CreatedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "created_at")

	if includeDetail {
		l.CreateTable(len(members), 0)
		for i, m := range members {
			pushTrafficSummaryTable(l, m)
			l.RawSetInt(-2, i+1)
		}
		l.SetField(-2, "items")
		pushArtifactMetadataArray(l, f.Artifacts)
		l.SetField(-2, "artifacts")
		l.CreateTable(len(f.Retests), 0)
		for i, r := range f.Retests {
			pushFindingRetestTable(l, r, retestMembers[r.ID], true)
			l.RawSetInt(-2, i+1)
		}
		l.SetField(-2, "retests")
	}
}

func parseLuaTestCaseFields(l *lua.State, argIdx int, allowRequests bool) (domain.TestCaseMutation, []uuid.UUID) {
	lua.CheckType(l, argIdx, lua.TypeTable)
	var (
		mutation domain.TestCaseMutation
		requests []uuid.UUID
	)
	l.PushNil()
	for l.Next(argIdx) {
		if l.TypeOf(-2) != lua.TypeString {
			l.Pop(2)
			lua.ArgumentError(l, argIdx, "field names must be strings")
			return domain.TestCaseMutation{}, nil
		}
		key, _ := l.ToString(-2)
		switch key {
		case "title":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "title must be a string")
				return domain.TestCaseMutation{}, nil
			}
			v, _ := l.ToString(-1)
			mutation.Title = &v
		case "description":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "description must be a string")
				return domain.TestCaseMutation{}, nil
			}
			v, _ := l.ToString(-1)
			mutation.Description = &v
		case "category":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "category must be a string")
				return domain.TestCaseMutation{}, nil
			}
			v, _ := l.ToString(-1)
			mutation.Category = &v
		case "tags":
			tags := parseLuaStringArray(l, -1, argIdx, "tags")
			mutation.Tags = &tags
		case "note":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "note must be a string")
				return domain.TestCaseMutation{}, nil
			}
			v, _ := l.ToString(-1)
			mutation.Note = &v
		case "requests":
			if !allowRequests {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "requests can only be set on create")
				return domain.TestCaseMutation{}, nil
			}
			requests = parseLuaUUIDArray(l, -1, argIdx, "requests")
		default:
			l.Pop(2)
			lua.ArgumentError(l, argIdx, "unknown field "+key)
			return domain.TestCaseMutation{}, nil
		}
		l.Pop(1)
	}
	return mutation, requests
}

func parseLuaFindingFields(l *lua.State, argIdx int, allowRequests bool) (domain.FindingMutation, []uuid.UUID) {
	lua.CheckType(l, argIdx, lua.TypeTable)
	var (
		mutation domain.FindingMutation
		requests []uuid.UUID
	)
	l.PushNil()
	for l.Next(argIdx) {
		if l.TypeOf(-2) != lua.TypeString {
			l.Pop(2)
			lua.ArgumentError(l, argIdx, "field names must be strings")
			return domain.FindingMutation{}, nil
		}
		key, _ := l.ToString(-2)
		switch key {
		case "title":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "title must be a string")
				return domain.FindingMutation{}, nil
			}
			v, _ := l.ToString(-1)
			mutation.Title = &v
		case "severity":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "severity must be a string")
				return domain.FindingMutation{}, nil
			}
			raw, _ := l.ToString(-1)
			canonical, ok := domain.CanonicalFindingSeverity(raw)
			if !ok {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, fmt.Sprintf("invalid severity %q", raw))
				return domain.FindingMutation{}, nil
			}
			mutation.Severity = &canonical
		case "cvss_vector":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "cvss_vector must be a string")
				return domain.FindingMutation{}, nil
			}
			v, _ := l.ToString(-1)
			mutation.CVSSVector = &v
		case "cvss_score":
			if l.TypeOf(-1) != lua.TypeNumber {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "cvss_score must be a number")
				return domain.FindingMutation{}, nil
			}
			v, _ := l.ToNumber(-1)
			if math.IsNaN(v) || math.IsInf(v, 0) {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "cvss_score must be finite")
				return domain.FindingMutation{}, nil
			}
			mutation.CVSSScore = &v
		case "writeup":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "writeup must be a string")
				return domain.FindingMutation{}, nil
			}
			v, _ := l.ToString(-1)
			mutation.WriteUp = &v
		case "treatment_plan":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "treatment_plan must be a string")
				return domain.FindingMutation{}, nil
			}
			v, _ := l.ToString(-1)
			mutation.TreatmentPlan = &v
		case "test_case_id":
			mutation.TestCaseIDSet = true
			if l.TypeOf(-1) == lua.TypeUserData {
				if _, isNull := l.ToUserData(-1).(nullSentinel); isNull {
					mutation.TestCaseID = nil
					break
				}
			}
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "test_case_id must be a UUID string, empty string, or marasi.null")
				return domain.FindingMutation{}, nil
			}
			raw, _ := l.ToString(-1)
			if raw == "" {
				mutation.TestCaseID = nil
			} else {
				parsed, err := uuid.Parse(raw)
				if err != nil {
					l.Pop(2)
					lua.ArgumentError(l, argIdx, "test_case_id must be a valid UUID")
					return domain.FindingMutation{}, nil
				}
				mutation.TestCaseID = &parsed
			}
		case "requests":
			if !allowRequests {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "requests can only be set on create")
				return domain.FindingMutation{}, nil
			}
			requests = parseLuaUUIDArray(l, -1, argIdx, "requests")
		default:
			l.Pop(2)
			lua.ArgumentError(l, argIdx, "unknown field "+key)
			return domain.FindingMutation{}, nil
		}
		l.Pop(1)
	}
	return mutation, requests
}

func parseLuaFindingRetestFields(l *lua.State, argIdx int, allowRequests bool) (domain.RetestMutation, []uuid.UUID) {
	lua.CheckType(l, argIdx, lua.TypeTable)
	var (
		mutation domain.RetestMutation
		requests []uuid.UUID
	)
	l.PushNil()
	for l.Next(argIdx) {
		if l.TypeOf(-2) != lua.TypeString {
			l.Pop(2)
			lua.ArgumentError(l, argIdx, "field names must be strings")
			return domain.RetestMutation{}, nil
		}
		key, _ := l.ToString(-2)
		switch key {
		case "status":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "status must be a string")
				return domain.RetestMutation{}, nil
			}
			raw, _ := l.ToString(-1)
			canonical, ok := domain.CanonicalRetestStatus(raw)
			if !ok {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, fmt.Sprintf("invalid status %q: must be Fixed, Partial, or Vulnerable", raw))
				return domain.RetestMutation{}, nil
			}
			mutation.Status = &canonical
		case "note":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "note must be a string")
				return domain.RetestMutation{}, nil
			}
			v, _ := l.ToString(-1)
			mutation.Note = &v
		case "tested_at":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "tested_at must be an RFC 3339 timestamp string")
				return domain.RetestMutation{}, nil
			}
			raw, _ := l.ToString(-1)
			parsed, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "tested_at must be a valid RFC 3339 timestamp")
				return domain.RetestMutation{}, nil
			}
			utc := parsed.UTC()
			mutation.TestedAt = &utc
		case "requests":
			if !allowRequests {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "requests can only be set on create")
				return domain.RetestMutation{}, nil
			}
			requests = parseLuaUUIDArray(l, -1, argIdx, "requests")
		default:
			l.Pop(2)
			lua.ArgumentError(l, argIdx, "unknown field "+key)
			return domain.RetestMutation{}, nil
		}
		l.Pop(1)
	}
	return mutation, requests
}

func parseLuaArtifactFields(l *lua.State, argIdx int) (filename, mimeType string, data []byte) {
	lua.CheckType(l, argIdx, lua.TypeTable)
	var hasFilename, hasData bool
	l.PushNil()
	for l.Next(argIdx) {
		if l.TypeOf(-2) != lua.TypeString {
			l.Pop(2)
			lua.ArgumentError(l, argIdx, "artifact keys must be strings")
			return "", "", nil
		}
		key, _ := l.ToString(-2)
		switch key {
		case "filename":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "filename must be a string")
				return "", "", nil
			}
			filename, _ = l.ToString(-1)
			hasFilename = true
		case "mime_type":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "mime_type must be a string")
				return "", "", nil
			}
			mimeType, _ = l.ToString(-1)
		case "data":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "data must be a string")
				return "", "", nil
			}
			raw, _ := l.ToString(-1)
			data = []byte(raw)
			hasData = true
		default:
			l.Pop(2)
			lua.ArgumentError(l, argIdx, "unknown field "+key)
			return "", "", nil
		}
		l.Pop(1)
	}
	if !hasFilename || filename == "" {
		lua.ArgumentError(l, argIdx, "filename is required")
		return "", "", nil
	}
	if !hasData {
		lua.ArgumentError(l, argIdx, "data is required")
		return "", "", nil
	}
	if len(data) > domain.MaxArtifactSize {
		lua.Errorf(l, "%s", fmt.Sprintf("artifact exceeds maximum size of %d bytes", domain.MaxArtifactSize))
		return "", "", nil
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return filename, mimeType, data
}

func verifyTrafficPairsExist(l *lua.State, proxy ProxyService, ids []uuid.UUID) {
	if len(ids) == 0 {
		return
	}
	trafficRepo := resolveTrafficRepo(l, proxy)
	for _, reqID := range ids {
		if _, err := trafficRepo.GetRequestResponseRow(reqID); err != nil {
			lua.Errorf(l, "%s", fmt.Sprintf("request %s not found: %s", reqID, err.Error()))
			return
		}
	}
}

// RegisterLogbookType registers the "logbook" userdata type returned by
// marasi:logbook(), providing Routes-VM-only plain-Lua-table Test case and
// Finding reads under logbook:read and mutations under logbook:write.
func RegisterLogbookType(extension *Runtime, proxy ProxyService) {
	methods := []APIFunction{
		{
			Name:       "list_test_cases",
			Signature:  "() -> table",
			Summary:    "Lists all test cases in the open project as plain Lua tables.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				tcs, err := repo.ListTestCases()
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:list_test_cases: %s", err.Error()))
					return 0
				}
				l.CreateTable(len(tcs), 0)
				for i, tc := range tcs {
					pushTestCaseTable(l, tc, nil, false)
					l.RawSetInt(-2, i+1)
				}
				return 1
			},
		},
		{
			Name:       "get_test_case",
			Signature:  "(id: string) -> table",
			Summary:    "Returns one test case with its linked traffic items and artifact metadata.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "test case")

				tc, err := repo.GetTestCase(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:get_test_case %s: %s", id, err.Error()))
					return 0
				}
				members, err := repo.GetTestCaseRequests(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:get_test_case %s requests: %s", id, err.Error()))
					return 0
				}
				pushTestCaseTable(l, tc, members, true)
				return 1
			},
		},
		{
			Name:       "list_findings",
			Signature:  "() -> table",
			Summary:    "Lists all findings in the open project as plain Lua tables.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				findings, err := repo.ListFindings()
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:list_findings: %s", err.Error()))
					return 0
				}
				l.CreateTable(len(findings), 0)
				for i, f := range findings {
					pushFindingTable(l, f, nil, nil, false)
					l.RawSetInt(-2, i+1)
				}
				return 1
			},
		},
		{
			Name:       "get_finding",
			Signature:  "(id: string) -> table",
			Summary:    "Returns one finding with its linked traffic items, artifact metadata, and chronological retests.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "finding")

				f, err := repo.GetFinding(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:get_finding %s: %s", id, err.Error()))
					return 0
				}
				members, err := repo.GetFindingRequests(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:get_finding %s requests: %s", id, err.Error()))
					return 0
				}
				retestMembers, err := repo.ListFindingRetestRequestsByFinding(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:get_finding %s retest requests: %s", id, err.Error()))
					return 0
				}
				pushFindingTable(l, f, members, retestMembers, true)
				return 1
			},
		},
		{
			Name:       "create_test_case",
			Signature:  "(fields: {title: string, description?: string, category?: string, tags?: table, note?: string, requests?: table}) -> table",
			Summary:    "Creates a new test case and optionally links initial traffic pair IDs.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				mutation, requests := parseLuaTestCaseFields(l, 2, true)
				if mutation.Title == nil || *mutation.Title == "" {
					lua.ArgumentError(l, 2, "title is required")
					return 0
				}
				verifyTrafficPairsExist(l, handle.proxy, requests)

				id, err := uuid.NewV7()
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_test_case: %s", err.Error()))
					return 0
				}
				if requests == nil {
					requests = []uuid.UUID{}
				}
				tc := &domain.TestCase{
					ID:        id,
					Title:     *mutation.Title,
					Tags:      []string{},
					Requests:  requests,
					Artifacts: []*domain.ArtifactMetadata{},
				}
				if mutation.Description != nil {
					tc.Description = *mutation.Description
				}
				if mutation.Category != nil {
					tc.Category = *mutation.Category
				}
				if mutation.Tags != nil {
					tc.Tags = *mutation.Tags
				}
				if mutation.Note != nil {
					tc.Note = *mutation.Note
				}
				if err := repo.SaveTestCase(tc); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_test_case: %s", err.Error()))
					return 0
				}
				stored, err := repo.GetTestCase(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_test_case: %s", err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnTestCaseCreated(stored, requests)
				}
				pushTestCaseTable(l, stored, nil, false)
				return 1
			},
		},
		{
			Name:       "update_test_case",
			Signature:  "(id: string, fields: {title?: string, description?: string, category?: string, tags?: table, note?: string}) -> table",
			Summary:    "Updates supplied fields on an existing test case.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "test case")
				mutation, _ := parseLuaTestCaseFields(l, 3, false)
				if mutation.Title != nil && *mutation.Title == "" {
					lua.ArgumentError(l, 3, "title must not be empty")
					return 0
				}
				if _, err := repo.GetTestCase(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_test_case %s: %s", id, err.Error()))
					return 0
				}
				if err := repo.UpdateTestCase(id, mutation); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_test_case %s: %s", id, err.Error()))
					return 0
				}
				stored, err := repo.GetTestCase(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_test_case %s: %s", id, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnTestCaseUpdated(stored)
				}
				pushTestCaseTable(l, stored, nil, false)
				return 1
			},
		},
		{
			Name:       "delete_test_case",
			Signature:  "(id: string)",
			Summary:    "Deletes an existing test case.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "test case")
				if _, err := repo.GetTestCase(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:delete_test_case %s: %s", id, err.Error()))
					return 0
				}
				if err := repo.DeleteTestCase(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:delete_test_case %s: %s", id, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnTestCaseDeleted(id)
				}
				return 0
			},
		},
		{
			Name:       "link_test_case",
			Signature:  "(test_case_id: string, request_id: string)",
			Summary:    "Links a stored request/response pair to a test case.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				tcID := parseLuaUUIDArg(l, 2, "test case")
				reqID := parseLuaUUIDArg(l, 3, "traffic pair")
				if _, err := repo.GetTestCase(tcID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:link_test_case %s: %s", tcID, err.Error()))
					return 0
				}
				verifyTrafficPairsExist(l, handle.proxy, []uuid.UUID{reqID})
				if err := repo.LinkRequestToTestCase(tcID, reqID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:link_test_case %s/%s: %s", tcID, reqID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnTestCaseLinked(tcID, reqID)
				}
				return 0
			},
		},
		{
			Name:       "unlink_test_case",
			Signature:  "(test_case_id: string, request_id: string)",
			Summary:    "Unlinks a request/response pair from a test case.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				tcID := parseLuaUUIDArg(l, 2, "test case")
				reqID := parseLuaUUIDArg(l, 3, "traffic pair")
				if _, err := repo.GetTestCase(tcID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:unlink_test_case %s: %s", tcID, err.Error()))
					return 0
				}
				if err := repo.UnlinkRequestFromTestCase(tcID, reqID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:unlink_test_case %s/%s: %s", tcID, reqID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnTestCaseUnlinked(tcID, reqID)
				}
				return 0
			},
		},
		{
			Name:       "create_finding",
			Signature:  "(fields: {title: string, severity?: string, cvss_vector?: string, cvss_score?: number, writeup?: string, treatment_plan?: string, test_case_id?: string, requests?: table}) -> table",
			Summary:    "Creates a new finding and optionally associates a test case and initial traffic pair IDs.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				mutation, requests := parseLuaFindingFields(l, 2, true)
				if mutation.Title == nil || *mutation.Title == "" {
					lua.ArgumentError(l, 2, "title is required")
					return 0
				}
				if mutation.TestCaseIDSet && mutation.TestCaseID != nil {
					if _, err := repo.GetTestCase(*mutation.TestCaseID); err != nil {
						lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding test_case %s: %s", *mutation.TestCaseID, err.Error()))
						return 0
					}
				}
				verifyTrafficPairsExist(l, handle.proxy, requests)

				id, err := uuid.NewV7()
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding: %s", err.Error()))
					return 0
				}
				if requests == nil {
					requests = []uuid.UUID{}
				}
				f := &domain.Finding{
					ID:        id,
					Title:     *mutation.Title,
					Requests:  requests,
					Artifacts: []*domain.ArtifactMetadata{},
				}
				if err := domain.NormalizeFindingCVSS(&mutation, f); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding: %s", err.Error()))
					return 0
				}
				if mutation.Severity != nil {
					f.Severity = *mutation.Severity
				}
				if mutation.CVSSVector != nil {
					f.CVSSVector = *mutation.CVSSVector
				}
				if mutation.CVSSScore != nil {
					f.CVSSScore = *mutation.CVSSScore
				}
				if mutation.WriteUp != nil {
					f.WriteUp = *mutation.WriteUp
				}
				if mutation.TreatmentPlan != nil {
					f.TreatmentPlan = *mutation.TreatmentPlan
				}
				if mutation.TestCaseIDSet {
					f.TestCaseID = mutation.TestCaseID
				}
				if err := repo.SaveFinding(f); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding: %s", err.Error()))
					return 0
				}
				stored, err := repo.GetFinding(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding: %s", err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnFindingCreated(stored, requests)
				}
				pushFindingTable(l, stored, nil, nil, false)
				return 1
			},
		},
		{
			Name:       "update_finding",
			Signature:  "(id: string, fields: {title?: string, severity?: string, cvss_vector?: string, cvss_score?: number, writeup?: string, treatment_plan?: string, test_case_id?: string|null}) -> table",
			Summary:    "Updates supplied fields on an existing finding (pass marasi.null or \"\" for test_case_id to clear the link).",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "finding")
				mutation, _ := parseLuaFindingFields(l, 3, false)
				if mutation.Title != nil && *mutation.Title == "" {
					lua.ArgumentError(l, 3, "title must not be empty")
					return 0
				}
				existing, err := repo.GetFinding(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_finding %s: %s", id, err.Error()))
					return 0
				}
				if mutation.TestCaseIDSet && mutation.TestCaseID != nil {
					if _, err := repo.GetTestCase(*mutation.TestCaseID); err != nil {
						lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_finding test_case %s: %s", *mutation.TestCaseID, err.Error()))
						return 0
					}
				}
				if err := domain.NormalizeFindingCVSS(&mutation, existing); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_finding %s: %s", id, err.Error()))
					return 0
				}
				if err := repo.UpdateFinding(id, mutation); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_finding %s: %s", id, err.Error()))
					return 0
				}
				stored, err := repo.GetFinding(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_finding %s: %s", id, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnFindingUpdated(stored)
				}
				pushFindingTable(l, stored, nil, nil, false)
				return 1
			},
		},
		{
			Name:       "delete_finding",
			Signature:  "(id: string)",
			Summary:    "Deletes an existing finding.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "finding")
				if _, err := repo.GetFinding(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:delete_finding %s: %s", id, err.Error()))
					return 0
				}
				if err := repo.DeleteFinding(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:delete_finding %s: %s", id, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnFindingDeleted(id)
				}
				return 0
			},
		},
		{
			Name:       "link_finding",
			Signature:  "(finding_id: string, request_id: string)",
			Summary:    "Links a stored request/response pair to a finding.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				fID := parseLuaUUIDArg(l, 2, "finding")
				reqID := parseLuaUUIDArg(l, 3, "traffic pair")
				if _, err := repo.GetFinding(fID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:link_finding %s: %s", fID, err.Error()))
					return 0
				}
				verifyTrafficPairsExist(l, handle.proxy, []uuid.UUID{reqID})
				if err := repo.LinkRequestToFinding(fID, reqID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:link_finding %s/%s: %s", fID, reqID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnFindingLinked(fID, reqID)
				}
				return 0
			},
		},
		{
			Name:       "unlink_finding",
			Signature:  "(finding_id: string, request_id: string)",
			Summary:    "Unlinks a request/response pair from a finding.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				fID := parseLuaUUIDArg(l, 2, "finding")
				reqID := parseLuaUUIDArg(l, 3, "traffic pair")
				if _, err := repo.GetFinding(fID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:unlink_finding %s: %s", fID, err.Error()))
					return 0
				}
				if err := repo.UnlinkRequestFromFinding(fID, reqID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:unlink_finding %s/%s: %s", fID, reqID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnFindingUnlinked(fID, reqID)
				}
				return 0
			},
		},
		{
			Name:       "list_finding_retests",
			Signature:  "(finding_id: string) -> table",
			Summary:    "Lists all retests of a finding ordered chronologically by tested_at and creation order, each with its linked traffic items.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				findingID := parseLuaUUIDArg(l, 2, "finding")
				if _, err := repo.GetFinding(findingID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:list_finding_retests %s: %s", findingID, err.Error()))
					return 0
				}
				retests, err := repo.ListFindingRetests(findingID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:list_finding_retests %s: %s", findingID, err.Error()))
					return 0
				}
				membersByRetest, err := repo.ListFindingRetestRequestsByFinding(findingID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:list_finding_retests %s requests: %s", findingID, err.Error()))
					return 0
				}
				l.CreateTable(len(retests), 0)
				for i, retest := range retests {
					pushFindingRetestTable(l, retest, membersByRetest[retest.ID], true)
					l.RawSetInt(-2, i+1)
				}
				return 1
			},
		},
		{
			Name:       "get_finding_retest",
			Signature:  "(finding_id: string, retest_id: string) -> table",
			Summary:    "Returns one finding retest with its linked traffic items.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				findingID := parseLuaUUIDArg(l, 2, "finding")
				retestID := parseLuaUUIDArg(l, 3, "finding retest")
				retest, err := repo.GetFindingRetest(findingID, retestID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:get_finding_retest %s/%s: %s", findingID, retestID, err.Error()))
					return 0
				}
				members, err := repo.GetFindingRetestRequests(retestID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:get_finding_retest %s/%s requests: %s", findingID, retestID, err.Error()))
					return 0
				}
				pushFindingRetestTable(l, retest, members, true)
				return 1
			},
		},
		{
			Name:       "create_finding_retest",
			Signature:  "(finding_id: string, fields: {status: string, note?: string, tested_at?: string, requests?: table}) -> table",
			Summary:    "Creates a new retest on a finding with required status (Fixed, Partial, or Vulnerable) and optional note, tested_at, and initial traffic pair IDs.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				findingID := parseLuaUUIDArg(l, 2, "finding")
				mutation, requests := parseLuaFindingRetestFields(l, 3, true)
				if mutation.Status == nil {
					lua.ArgumentError(l, 3, "status is required")
					return 0
				}
				if _, err := repo.GetFinding(findingID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding_retest %s: %s", findingID, err.Error()))
					return 0
				}
				verifyTrafficPairsExist(l, handle.proxy, requests)

				id, err := uuid.NewV7()
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding_retest: %s", err.Error()))
					return 0
				}
				if requests == nil {
					requests = []uuid.UUID{}
				}
				now := time.Now().UTC()
				testedAt := now
				if mutation.TestedAt != nil {
					testedAt = *mutation.TestedAt
				}
				retest := &domain.Retest{
					ID:        id,
					FindingID: findingID,
					Status:    *mutation.Status,
					Requests:  requests,
					TestedAt:  testedAt,
					CreatedAt: now,
				}
				if mutation.Note != nil {
					retest.Note = *mutation.Note
				}
				if err := repo.SaveFindingRetest(retest); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding_retest %s: %s", findingID, err.Error()))
					return 0
				}
				stored, err := repo.GetFindingRetest(findingID, id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding_retest %s: %s", findingID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnFindingRetestCreated(stored, requests)
				}
				pushFindingRetestTable(l, stored, nil, false)
				return 1
			},
		},
		{
			Name:       "update_finding_retest",
			Signature:  "(finding_id: string, retest_id: string, fields: {status?: string, note?: string, tested_at?: string}) -> table",
			Summary:    "Updates supplied fields on an existing finding retest.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				findingID := parseLuaUUIDArg(l, 2, "finding")
				retestID := parseLuaUUIDArg(l, 3, "finding retest")
				mutation, _ := parseLuaFindingRetestFields(l, 4, false)
				if _, err := repo.GetFindingRetest(findingID, retestID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_finding_retest %s/%s: %s", findingID, retestID, err.Error()))
					return 0
				}
				if err := repo.UpdateFindingRetest(findingID, retestID, mutation); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_finding_retest %s/%s: %s", findingID, retestID, err.Error()))
					return 0
				}
				stored, err := repo.GetFindingRetest(findingID, retestID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:update_finding_retest %s/%s: %s", findingID, retestID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnFindingRetestUpdated(stored)
				}
				pushFindingRetestTable(l, stored, nil, false)
				return 1
			},
		},
		{
			Name:       "delete_finding_retest",
			Signature:  "(finding_id: string, retest_id: string)",
			Summary:    "Deletes an existing retest from a finding.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				findingID := parseLuaUUIDArg(l, 2, "finding")
				retestID := parseLuaUUIDArg(l, 3, "finding retest")
				if err := repo.DeleteFindingRetest(findingID, retestID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:delete_finding_retest %s/%s: %s", findingID, retestID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnFindingRetestDeleted(findingID, retestID)
				}
				return 0
			},
		},
		{
			Name:       "link_finding_retest",
			Signature:  "(finding_id: string, retest_id: string, request_id: string)",
			Summary:    "Links a stored request/response pair to a finding retest.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				findingID := parseLuaUUIDArg(l, 2, "finding")
				retestID := parseLuaUUIDArg(l, 3, "finding retest")
				reqID := parseLuaUUIDArg(l, 4, "traffic pair")
				if _, err := repo.GetFindingRetest(findingID, retestID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:link_finding_retest %s/%s: %s", findingID, retestID, err.Error()))
					return 0
				}
				verifyTrafficPairsExist(l, handle.proxy, []uuid.UUID{reqID})
				if err := repo.LinkRequestToFindingRetest(findingID, retestID, reqID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:link_finding_retest %s/%s/%s: %s", findingID, retestID, reqID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnFindingRetestLinked(findingID, retestID, reqID)
				}
				return 0
			},
		},
		{
			Name:       "unlink_finding_retest",
			Signature:  "(finding_id: string, retest_id: string, request_id: string)",
			Summary:    "Unlinks a request/response pair from a finding retest.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				findingID := parseLuaUUIDArg(l, 2, "finding")
				retestID := parseLuaUUIDArg(l, 3, "finding retest")
				reqID := parseLuaUUIDArg(l, 4, "traffic pair")
				if err := repo.UnlinkRequestFromFindingRetest(findingID, retestID, reqID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:unlink_finding_retest %s/%s/%s: %s", findingID, retestID, reqID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnFindingRetestUnlinked(findingID, retestID, reqID)
				}
				return 0
			},
		},
		{
			Name:       "get_artifact",
			Signature:  "(id: string) -> table",
			Summary:    "Returns an artifact's metadata and binary-safe raw data string.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "artifact")
				artifact, err := repo.GetArtifact(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:get_artifact %s: %s", id, err.Error()))
					return 0
				}
				pushArtifactTable(l, artifact, true)
				return 1
			},
		},
		{
			Name:       "create_finding_artifact",
			Signature:  "(finding_id: string, artifact: {filename: string, mime_type?: string, data: string}) -> table",
			Summary:    "Uploads a binary artifact (up to 20 MiB) attached to a finding and publishes artifact.created.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				findingID := parseLuaUUIDArg(l, 2, "finding")
				filename, mimeType, data := parseLuaArtifactFields(l, 3)
				if _, err := repo.GetFinding(findingID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding_artifact %s: %s", findingID, err.Error()))
					return 0
				}
				id, err := uuid.NewV7()
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding_artifact: %s", err.Error()))
					return 0
				}
				artifact := &domain.Artifact{
					ArtifactMetadata: &domain.ArtifactMetadata{
						ID:       id,
						Filename: filename,
						MimeType: mimeType,
						Size:     int64(len(data)),
					},
					FindingID: &findingID,
					Data:      data,
				}
				if err := repo.SaveArtifact(artifact); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding_artifact %s: %s", findingID, err.Error()))
					return 0
				}
				stored, err := repo.GetArtifact(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_finding_artifact %s: %s", findingID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnArtifactCreated(stored)
				}
				pushArtifactTable(l, stored, false)
				return 1
			},
		},
		{
			Name:       "create_test_case_artifact",
			Signature:  "(test_case_id: string, artifact: {filename: string, mime_type?: string, data: string}) -> table",
			Summary:    "Uploads a binary artifact (up to 20 MiB) attached to a test case and publishes artifact.created.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				testCaseID := parseLuaUUIDArg(l, 2, "test case")
				filename, mimeType, data := parseLuaArtifactFields(l, 3)
				if _, err := repo.GetTestCase(testCaseID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_test_case_artifact %s: %s", testCaseID, err.Error()))
					return 0
				}
				id, err := uuid.NewV7()
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_test_case_artifact: %s", err.Error()))
					return 0
				}
				artifact := &domain.Artifact{
					ArtifactMetadata: &domain.ArtifactMetadata{
						ID:       id,
						Filename: filename,
						MimeType: mimeType,
						Size:     int64(len(data)),
					},
					TestCaseID: &testCaseID,
					Data:       data,
				}
				if err := repo.SaveArtifact(artifact); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_test_case_artifact %s: %s", testCaseID, err.Error()))
					return 0
				}
				stored, err := repo.GetArtifact(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:create_test_case_artifact %s: %s", testCaseID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnArtifactCreated(stored)
				}
				pushArtifactTable(l, stored, false)
				return 1
			},
		},
		{
			Name:       "delete_artifact",
			Signature:  "(id: string)",
			Summary:    "Deletes an existing artifact and publishes artifact.deleted.",
			VM:         VMRoutes,
			Permission: domain.PermissionLogbookWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
				repo := resolveReportingRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "artifact")
				if _, err := repo.GetArtifact(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:delete_artifact %s: %s", id, err.Error()))
					return 0
				}
				if err := repo.DeleteArtifact(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("logbook:delete_artifact %s: %s", id, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LogbookEventObserver); ok && obs != nil {
					obs.OnArtifactDeleted(id)
				}
				return 0
			},
		},
	}

	RegisterType(extension, "logbook", "Routes-VM-only plain-table access to Test cases and Findings, from marasi:logbook().", methods, func(l *lua.State) int {
		_ = lua.CheckUserData(l, 1, "logbook").(*logbookHandle)
		l.PushString("ExtensionLogbook")
		return 1
	})
}
