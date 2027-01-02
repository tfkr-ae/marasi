package extensions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func newBenchmarkHooksRuntime(b *testing.B, pkgID, hooksLua string) *Runtime {
	b.Helper()
	id := uuid.Must(uuid.NewV7())
	proxy := &mockProxyService{}
	rt := &Runtime{
		Data: &domain.Extension{
			ID:        id,
			Name:      pkgID,
			PackageID: strPtr(pkgID),
			Enabled:   true,
			State:     domain.ExtensionStateInstalled,
		},
	}
	rt.SetParentExecutionContext(context.Background())
	b.Cleanup(rt.UnloadVM)

	err := rt.PreparePackage(context.Background(), proxy, nil, PackageSpec{
		PackageID:          pkgID,
		HooksLua:           strPtr(hooksLua),
		Index:              &domain.ExtensionIndex{Hooks: []domain.ExtensionHook{domain.ExtensionHookRequest}, Routes: map[string]domain.ExtensionIndexRoute{}},
		Permissions:        []domain.ExtensionPermission{domain.PermissionHooksRead},
		GrantedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
	})
	if err != nil {
		b.Fatalf("PreparePackage(%s): %v", pkgID, err)
	}
	return rt
}

func BenchmarkCallPackagedHook(b *testing.B) {
	b.Run("noop", func(b *testing.B) {
		rt := newBenchmarkHooksRuntime(b, "tfkr/bench-noop", `return { request = function(req) end }`)
		httpReq := httptest.NewRequest(http.MethodGet, "https://example.com/api/items", nil)
		req := &Request{
			Request:  httpReq,
			ID:       uuid.New(),
			Metadata: map[string]any{},
		}
		ctx := context.Background()

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if err := rt.callPackagedHook(ctx, domain.ExtensionHookRequest, "req", req); err != nil {
				b.Fatalf("callPackagedHook: %v", err)
			}
		}
	})

	b.Run("lightweight_inspect", func(b *testing.B) {
		rt := newBenchmarkHooksRuntime(b, "tfkr/bench-light", `
return {
	request = function(req)
		if req:method() == "POST" then
			local _ = req:headers():get("X-Bench")
		end
	end,
}
`)
		httpReq := httptest.NewRequest(http.MethodPost, "https://example.com/api/items", nil)
		httpReq.Header.Set("X-Bench", "ok")
		req := &Request{
			Request:  httpReq,
			ID:       uuid.New(),
			Metadata: map[string]any{},
		}
		ctx := context.Background()

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if err := rt.callPackagedHook(ctx, domain.ExtensionHookRequest, "req", req); err != nil {
				b.Fatalf("callPackagedHook: %v", err)
			}
		}
	})

	b.Run("cancellable_ctx", func(b *testing.B) {
		rt := newBenchmarkHooksRuntime(b, "tfkr/bench-cancel-ctx", `return { request = function(req) end }`)
		reqCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		httpReq := httptest.NewRequest(http.MethodGet, "https://example.com/api/items", nil).WithContext(reqCtx)
		req := &Request{
			Request:  httpReq,
			ID:       uuid.New(),
			Metadata: map[string]any{},
		}

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if err := rt.callPackagedHook(reqCtx, domain.ExtensionHookRequest, "req", req); err != nil {
				b.Fatalf("callPackagedHook: %v", err)
			}
		}
	})
}
