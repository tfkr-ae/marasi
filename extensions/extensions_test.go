package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
)

type erroringReader struct{}

func (er *erroringReader) Read(p []byte) (n int, err error) {
	return 0, errors.New("forced error")
}

func (er *erroringReader) Close() error {
	return nil
}

type mockProxyService struct {
	GetScopeFunc         func() (*scope.Store, error)
	GetClientFunc        func() (*http.Client, error)
	WriteLogFunc         func(level string, message string, options ...func(log *domain.Log) error) error
	GetExtensionRepoFunc func() (domain.ExtensionRepository, error)
	GetTrafficRepoFunc   func() (domain.TrafficRepository, error)
}

func (m *mockProxyService) GetScope() (*scope.Store, error) {
	if m.GetScopeFunc != nil {
		return m.GetScopeFunc()
	}
	return scope.NewMemory(), nil
}

func (m *mockProxyService) GetClient() (*http.Client, error) {
	if m.GetClientFunc != nil {
		return m.GetClientFunc()
	}
	return http.DefaultClient, nil
}

func (m *mockProxyService) WriteLog(level string, message string, options ...func(log *domain.Log) error) error {
	if m.WriteLogFunc != nil {
		return m.WriteLogFunc(level, message, options...)
	}
	return nil
}

func (m *mockProxyService) GetExtensionRepo() (domain.ExtensionRepository, error) {
	if m.GetExtensionRepoFunc != nil {
		return m.GetExtensionRepoFunc()
	}
	return nil, nil
}

func (m *mockProxyService) GetTrafficRepo() (domain.TrafficRepository, error) {
	if m.GetTrafficRepoFunc != nil {
		return m.GetTrafficRepoFunc()
	}
	return nil, nil
}

type mockExtensionRepo struct{}

func (m *mockExtensionRepo) GetExtensions() ([]*domain.Extension, error) { return nil, nil }
func (m *mockExtensionRepo) GetExtensionByUUID(id uuid.UUID) (*domain.Extension, error) {
	return nil, nil
}
func (m *mockExtensionRepo) SetExtensionEnabledByUUID(id uuid.UUID, enabled bool) error {
	return nil
}
func (m *mockExtensionRepo) InsertPackageExtension(extension *domain.Extension, files []domain.ExtensionFile) error {
	return nil
}
func (m *mockExtensionRepo) ReplacePackageExtension(extension *domain.Extension, files []domain.ExtensionFile) error {
	return nil
}
func (m *mockExtensionRepo) ReattachPackageExtension(extension *domain.Extension, files []domain.ExtensionFile) (*domain.Extension, error) {
	return nil, nil
}
func (m *mockExtensionRepo) GetExtensionFiles(extensionID uuid.UUID) ([]domain.ExtensionFile, error) {
	return nil, nil
}
func (m *mockExtensionRepo) GetExtensionFile(extensionID uuid.UUID, path string) (*domain.ExtensionFile, error) {
	return nil, nil
}
func (m *mockExtensionRepo) HasExtensionFiles(extensionID uuid.UUID) (bool, error) {
	return false, nil
}
func (m *mockExtensionRepo) GetExtensionSnapshot(ctx context.Context, id uuid.UUID) (*domain.Extension, []domain.ExtensionFile, error) {
	return nil, nil, nil
}
func (m *mockExtensionRepo) EvaluateStoredPackage(ctx context.Context, extension *domain.Extension) (*domain.EvaluatedExtensionPackage, error) {
	return nil, nil
}
func (m *mockExtensionRepo) ComputeExtensionDataFingerprint(ctx context.Context, id uuid.UUID) (string, error) {
	return domain.EmptyExtensionDataFingerprint(), nil
}
func (m *mockExtensionRepo) GetExtensionImportedDataSummary(ctx context.Context, id uuid.UUID) (domain.ExtensionImportedDataSummary, error) {
	return domain.ExtensionImportedDataSummary{Kinds: []string{}}, nil
}
func (m *mockExtensionRepo) ClearExtensionData(id uuid.UUID) error { return nil }
func (m *mockExtensionRepo) MarkExtensionRemoved(id uuid.UUID, removedAt time.Time) (*domain.Extension, error) {
	return nil, nil
}
func (m *mockExtensionRepo) PurgeExtensionByUUID(id uuid.UUID) error  { return nil }
func (m *mockExtensionRepo) DeleteExtensionByUUID(id uuid.UUID) error { return nil }

type mockTrafficRepo struct {
	summaryData   []*domain.RequestResponseSummary
	rowData       map[uuid.UUID]*domain.RequestResponseRow
	metadataStore map[uuid.UUID]map[string]any
	noteStore     map[uuid.UUID]string
	forceError    bool
}

func (m *mockTrafficRepo) NextPairNumber() int64                        { return 0 }
func (m *mockTrafficRepo) InsertRequest(req *domain.ProxyRequest) error { return nil }
func (m *mockTrafficRepo) InsertResponse(res *domain.ProxyResponse) error {
	return nil
}
func (m *mockTrafficRepo) GetRequestResponseSummary() ([]*domain.RequestResponseSummary, error) {
	if m.forceError {
		return nil, errors.New("forced repo error")
	}
	if m.summaryData != nil {
		return m.summaryData, nil
	}
	return []*domain.RequestResponseSummary{}, nil
}

func (m *mockTrafficRepo) ListTraffic(q domain.TrafficQuery) (domain.TrafficPage, error) {
	if m.forceError {
		return domain.TrafficPage{}, errors.New("forced repo error")
	}
	complete := map[domain.JobName]bool{domain.JobTrafficIndex: true}
	if m.summaryData != nil {
		return domain.TrafficPage{Items: m.summaryData, Complete: complete}, nil
	}
	return domain.TrafficPage{Items: []*domain.RequestResponseSummary{}, Complete: complete}, nil
}

func (m *mockTrafficRepo) ListTrafficContext(_ context.Context, q domain.TrafficQuery) (domain.TrafficPage, error) {
	return m.ListTraffic(q)
}

func (m *mockTrafficRepo) CountTrafficContext(_ context.Context, q domain.TrafficCountQuery) (domain.TrafficCount, error) {
	return m.CountTraffic(q)
}

func (m *mockTrafficRepo) CountContentTypesContext(context.Context) (domain.ContentTypeCounts, error) {
	return m.CountContentTypes()
}

func (m *mockTrafficRepo) CountTraffic(q domain.TrafficCountQuery) (domain.TrafficCount, error) {
	return domain.TrafficCount{Count: len(m.summaryData), Complete: map[domain.JobName]bool{domain.JobTrafficIndex: true}}, nil
}

func (m *mockTrafficRepo) CountTrafficByPathContext(_ context.Context, q domain.TrafficPathCountQuery) (domain.TrafficPathCounts, error) {
	return m.CountTrafficByPath(q)
}

func (m *mockTrafficRepo) CountTrafficByPath(domain.TrafficPathCountQuery) (domain.TrafficPathCounts, error) {
	return domain.TrafficPathCounts{}, nil
}

func (m *mockTrafficRepo) CountTrafficByFieldContext(_ context.Context, q domain.TrafficFieldCountQuery) (domain.TrafficFieldCounts, error) {
	return m.CountTrafficByField(q)
}

func (m *mockTrafficRepo) CountTrafficByField(domain.TrafficFieldCountQuery) (domain.TrafficFieldCounts, error) {
	return domain.TrafficFieldCounts{Counts: []*domain.TrafficFieldCount{}}, nil
}

func (m *mockTrafficRepo) ListSitemapChildren(context.Context, domain.SitemapQuery) (domain.SitemapPage, error) {
	return domain.SitemapPage{}, errors.New("not implemented")
}

func (m *mockTrafficRepo) ListSitemapLevels(context.Context, domain.SitemapLevelsQuery) (domain.SitemapLevels, error) {
	return domain.SitemapLevels{}, errors.New("not implemented")
}

func (m *mockTrafficRepo) GetRequestResponseRow(id uuid.UUID) (*domain.RequestResponseRow, error) {
	if m.forceError {
		return nil, errors.New("forced repo error")
	}
	if row, ok := m.rowData[id]; ok {
		return row, nil
	}
	return nil, errors.New("row not found")
}

func (m *mockTrafficRepo) GetRequestResponseRows(ids []uuid.UUID) ([]*domain.RequestResponseRow, error) {
	if m.forceError {
		return nil, errors.New("forced repo error")
	}

	reqRows := make([]*domain.RequestResponseRow, 0, len(ids))
	for _, id := range ids {
		if row, ok := m.rowData[id]; ok {
			reqRows = append(reqRows, row)
		}
	}

	return reqRows, nil
}

func (m *mockTrafficRepo) GetMetadata(id uuid.UUID) (map[string]any, error) {
	if m.forceError {
		return nil, errors.New("forced repo error")
	}
	if meta, ok := m.metadataStore[id]; ok {
		return meta, nil
	}
	return make(map[string]any), nil
}

func (m *mockTrafficRepo) UpdateMetadata(metadata map[string]any, ids ...uuid.UUID) error {
	if m.forceError {
		return errors.New("forced repo error")
	}
	if m.metadataStore == nil {
		m.metadataStore = make(map[uuid.UUID]map[string]any)
	}
	for _, id := range ids {
		m.metadataStore[id] = metadata
	}
	return nil
}

func (m *mockTrafficRepo) GetNote(id uuid.UUID) (string, error) {
	if m.forceError {
		return "", errors.New("forced repo error")
	}
	if note, ok := m.noteStore[id]; ok {
		return note, nil
	}
	return "", nil
}

func (m *mockTrafficRepo) UpdateNote(id uuid.UUID, note string) error {
	if m.forceError {
		return errors.New("forced repo error")
	}
	if m.noteStore == nil {
		m.noteStore = make(map[uuid.UUID]string)
	}
	m.noteStore[id] = note
	return nil
}

func (m *mockTrafficRepo) DeleteNote(id uuid.UUID) error {
	if m.forceError {
		return errors.New("forced repo error")
	}
	if _, ok := m.noteStore[id]; !ok {
		return errors.New("note not found")
	}
	delete(m.noteStore, id)
	return nil
}

func (m *mockTrafficRepo) ListNotes(cursor *uuid.UUID, limit int) ([]*domain.RequestResponseSummary, *uuid.UUID, error) {
	if m.forceError {
		return nil, nil, errors.New("forced repo error")
	}
	return []*domain.RequestResponseSummary{}, nil, nil
}

func (m *mockTrafficRepo) SearchByMetadata(path string, value any) ([]*domain.RequestResponseSummary, error) {
	if m.forceError {
		return nil, errors.New("forced repo error")
	}
	if m.summaryData != nil {
		return m.summaryData, nil
	}
	return []*domain.RequestResponseSummary{}, nil
}

func (m *mockTrafficRepo) CountContentTypes() (domain.ContentTypeCounts, error) {
	if m.forceError {
		return domain.ContentTypeCounts{}, errors.New("forced repo error")
	}
	return domain.ContentTypeCounts{Counts: []*domain.ContentTypeCount{}}, nil
}

func (m *mockTrafficRepo) LinkTraffic(domain.Selection, domain.LinkTarget) (int, error) {
	return 0, errors.New("not implemented")
}

func (m *mockTrafficRepo) UnlinkTraffic(domain.Selection, domain.LinkTarget) (int, error) {
	return 0, errors.New("not implemented")
}

func (m *mockTrafficRepo) SetHighlight(domain.Selection, int) (int, error) {
	return 0, errors.New("not implemented")
}

func (m *mockTrafficRepo) ClearHighlight(domain.Selection) (int, error) {
	return 0, errors.New("not implemented")
}

func (m *mockTrafficRepo) SetMetadataKey(domain.Selection, string, json.RawMessage) (int, error) {
	return 0, errors.New("not implemented")
}

func (m *mockTrafficRepo) ClearMetadataKey(domain.Selection, string) (int, error) {
	return 0, errors.New("not implemented")
}

func (m *mockTrafficRepo) AppendNote(domain.Selection, string) (int, error) {
	return 0, errors.New("not implemented")
}

func (m *mockTrafficRepo) ClearNotes(domain.Selection) (int, error) {
	return 0, errors.New("not implemented")
}

func (m *mockTrafficRepo) DeleteTraffic(domain.Selection) (int, error) {
	return 0, errors.New("not implemented")
}

func (m *mockTrafficRepo) SelectionIncludes(domain.Selection, []uuid.UUID) ([]uuid.UUID, error) {
	return nil, errors.New("not implemented")
}

func allExtensionPermissions() []domain.ExtensionPermission {
	return []domain.ExtensionPermission{
		domain.PermissionHooksRead,
		domain.PermissionHooksWrite,
		domain.PermissionTrafficRead,
		domain.PermissionTrafficWrite,
		domain.PermissionLogbookRead,
		domain.PermissionLogbookWrite,
		domain.PermissionLaunchpadRead,
		domain.PermissionLaunchpadWrite,
		domain.PermissionScopeRead,
		domain.PermissionScopeWrite,
		domain.PermissionNetwork,
		domain.PermissionUINavigate,
	}
}

func setupTestExtension(t *testing.T, _ string, options ...func(*Runtime) error) (*Runtime, *mockProxyService) {
	t.Helper()

	id, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("generating uuid : %v", err)
	}
	pkgID := "tfkr/test-extension"
	hooksLua := `return {}`
	routesLua := `return { noop = function() return nil end }`
	ext := &domain.Extension{
		ID:        id,
		PackageID: &pkgID,
		Name:      "test-extension",
		HooksLua:  &hooksLua,
		RoutesLua: &routesLua,
		Enabled:   true,
	}
	runtime := &Runtime{Data: ext}
	runtime.SetParentExecutionContext(context.Background())
	t.Cleanup(runtime.UnloadVM)

	mockProxy := &mockProxyService{}
	perms := allExtensionPermissions()

	err = runtime.PreparePackage(context.Background(), mockProxy, options, PackageSpec{
		PackageID:          pkgID,
		HooksLua:           &hooksLua,
		RoutesLua:          &routesLua,
		Index:              &domain.ExtensionIndex{Hooks: []domain.ExtensionHook{}, Routes: map[string]domain.ExtensionIndexRoute{"noop": {}}},
		Permissions:        perms,
		GrantedPermissions: perms,
	})
	if err != nil {
		t.Fatalf("preparing packaged state: %v", err)
	}

	return runtime, mockProxy
}

// evalInVM executes code directly inside ext's routes or hooks VM (with active
// ExecutionContext and VM lock) and returns the top stack value converted by GoValue.
func evalInVM(ext *Runtime, kind VMScope, code string) (any, error) {
	gen := ext.currentGeneration()
	if gen == nil {
		return nil, ErrExtensionVMNotLoaded
	}
	vm := gen.routesVM
	if kind == VMHooks {
		vm = gen.hooksVM
	}
	if vm == nil {
		return nil, ErrExtensionVMNotLoaded
	}
	unlock, err := vm.lock.acquire(context.Background(), contextDone(gen.ctx))
	if err != nil {
		return nil, err
	}
	defer unlock()

	end := ext.beginVMExecution(context.Background(), vm, false)
	defer end()

	top := vm.state.Top()
	defer vm.state.SetTop(top)

	if err := lua.DoString(vm.state, code); err != nil {
		return nil, popLuaError(vm.state, err)
	}
	if vm.state.Top() > top {
		return GoValue(vm.state, -1), nil
	}
	return nil, nil
}

// setVMGlobal sets a userdata global on the given packaged VM for unit tests.
func setVMGlobal(ext *Runtime, kind VMScope, name, typeName string, value any) {
	gen := ext.currentGeneration()
	vm := gen.routesVM
	if kind == VMHooks {
		vm = gen.hooksVM
	}
	vm.state.PushUserData(value)
	lua.SetMetaTableNamed(vm.state, typeName)
	vm.state.SetGlobal(name)
}

// getVMGlobal reads a global userdata/value from the given packaged VM for unit tests.
func getVMGlobal(ext *Runtime, kind VMScope, name string) any {
	gen := ext.currentGeneration()
	vm := gen.routesVM
	if kind == VMHooks {
		vm = gen.hooksVM
	}
	vm.state.Global(name)
	defer vm.state.Pop(1)
	return GoValue(vm.state, -1)
}

type luaCase struct {
	name          string
	luaCode       string
	validatorFunc func(t *testing.T, got any)
}

func runLuaCases(t *testing.T, cases []luaCase) {
	t.Helper()
	typeCases := make([]luaTypeCase, len(cases))
	for i, tt := range cases {
		typeCases[i] = luaTypeCase{name: tt.name, luaCode: tt.luaCode, validatorFunc: func(t *testing.T, _ *Runtime, got any) {
			tt.validatorFunc(t, got)
		}}
	}
	runLuaTypeCases(t, typeCases)
}

type luaTypeCase struct {
	name          string
	luaCode       string
	options       []func(*Runtime) error
	validatorFunc func(t *testing.T, ext *Runtime, got any)
}

func runLuaTypeCases(t *testing.T, cases []luaTypeCase) {
	t.Helper()
	runLuaTypeCasesInVM(t, VMRoutes, cases)
}

func runLuaTypeCasesInVM(t *testing.T, kind VMScope, cases []luaTypeCase) {
	t.Helper()
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			extension, _ := setupTestExtension(t, "")
			for _, opt := range tt.options {
				if err := opt(extension); err != nil {
					t.Fatalf("applying test option: %v", err)
				}
			}
			got, err := evalInVM(extension, kind, tt.luaCode)
			if err != nil {
				t.Fatalf("executing lua code %s : %v", tt.luaCode, err)
			}
			tt.validatorFunc(t, extension, got)
		})
	}
}
