package service

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func newBenchmarkExtensionLifecycle() (*ProjectLifecycle, uuid.UUID) {
	id := uuid.Must(uuid.NewV7())
	apiLevel := APILevel
	perms := []domain.ExtensionPermission{
		domain.PermissionHooksRead,
		domain.PermissionTrafficRead,
		domain.PermissionScopeRead,
		domain.PermissionNetwork,
	}
	state := &extensionEvalState{
		ID:     id,
		State:  domain.ExtensionStateInstalled,
		Status: domain.ExtensionStatusEnabled,
		Digest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Manifest: &domain.ExtensionManifest{
			ID:          "tfkr/bench-rig",
			Name:        "Bench Rig",
			Version:     "1.0.0",
			Description: "Benchmark fixture rig",
			Author:      "tfkr",
			Permissions: perms,
			Actions: []domain.ExtensionAction{
				{ID: "inspect", Label: "Inspect", On: domain.ExtensionActionOnPair, Route: "inspect"},
				{ID: "replay", Label: "Replay", On: domain.ExtensionActionOnPair, Route: "replay"},
			},
			Secrets: []domain.ExtensionSecretSpec{
				{Key: "api_key", Label: "API Key"},
				{Key: "webhook_secret", Label: "Webhook Secret"},
			},
			Settings: domain.ExtensionSettings{
				{Key: "mode", Label: "Mode", Type: domain.ExtensionSettingChoice, Default: "fast", Choices: []string{"fast", "deep"}},
				{Key: "limit", Label: "Limit", Type: domain.ExtensionSettingNumber, Default: float64(50)},
				{Key: "enabled_flag", Label: "Enabled", Type: domain.ExtensionSettingBoolean, Default: true},
			},
			Clients:     json.RawMessage(`{"marasi-app":{"entry":"assets/index.html"}}`),
			MinAPILevel: &apiLevel,
		},
		Index: &domain.ExtensionIndex{
			Hooks: []domain.ExtensionHook{domain.ExtensionHookRequest, domain.ExtensionHookResponse},
			Routes: map[string]domain.ExtensionIndexRoute{
				"inspect": {ReadOnly: true, Description: "Inspect a pair"},
				"replay":  {ReadOnly: false, Description: "Replay a pair"},
				"status":  {ReadOnly: true, Description: "Return status"},
				"reset":   {ReadOnly: false, Description: "Reset state"},
			},
			OnLoad: true,
		},
		Permissions:         perms,
		GrantedPermissions:  perms,
		ReplacedPermissions: []domain.ExtensionPermission{domain.PermissionHooksRead},
		ExtensionToken:      domain.ComputeExtensionToken("sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", perms),
		HasHooksLua:         true,
		HasRoutesLua:        true,
	}

	lifecycle := &ProjectLifecycle{
		open: &openProject{
			extStates: map[uuid.UUID]*extensionEvalState{
				id: state,
			},
		},
	}
	return lifecycle, id
}

func BenchmarkExtensionToken(b *testing.B) {
	lifecycle, id := newBenchmarkExtensionLifecycle()
	var token string
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		token = lifecycle.extensionToken(id)
	}
	if token == "" {
		b.Fatal("expected non-empty token")
	}
}

func BenchmarkResolveExtensionStatusForFn(b *testing.B) {
	lifecycle, id := newBenchmarkExtensionLifecycle()
	var status domain.ExtensionStatus
	var exists bool
	var err error
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		status, exists, err = resolveExtensionStatusForFn(lifecycle, nil, id)
	}
	if err != nil || !exists || status != domain.ExtensionStatusEnabled {
		b.Fatalf("unexpected result: status=%q exists=%v err=%v", status, exists, err)
	}
}

func BenchmarkExtensionState(b *testing.B) {
	lifecycle, id := newBenchmarkExtensionLifecycle()
	var st extensionEvalState
	var ok bool
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		st, ok = lifecycle.extensionState(id)
	}
	if !ok || st.Manifest == nil || st.Index == nil {
		b.Fatalf("unexpected state: ok=%v st=%+v", ok, st)
	}
}

func TestExtensionStateReadsZeroAllocs(t *testing.T) {
	lifecycle, id := newBenchmarkExtensionLifecycle()

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{
			name: "extensionToken",
			fn: func() {
				if tok := lifecycle.extensionToken(id); tok == "" {
					t.Fatal("expected non-empty token")
				}
			},
		},
		{
			name: "extensionStatus",
			fn: func() {
				if status, ok := lifecycle.extensionStatus(id); !ok || status != domain.ExtensionStatusEnabled {
					t.Fatalf("unexpected status=%q ok=%v", status, ok)
				}
			},
		},
		{
			name: "resolveExtensionStatusForFn",
			fn: func() {
				if status, exists, err := resolveExtensionStatusForFn(lifecycle, nil, id); err != nil || !exists || status != domain.ExtensionStatusEnabled {
					t.Fatalf("unexpected status=%q exists=%v err=%v", status, exists, err)
				}
			},
		},
		{
			name: "extensionState",
			fn: func() {
				if st, ok := lifecycle.extensionState(id); !ok || st.Manifest == nil || st.Index == nil {
					t.Fatalf("unexpected state ok=%v st=%+v", ok, st)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, tc.fn)
			if allocs != 0 {
				t.Fatalf("\nwanted:\n0 allocs/op for %s\ngot:\n%.2f allocs/op", tc.name, allocs)
			}
		})
	}
}

func TestExtensionStateImmutableSnapshotsConcurrent(t *testing.T) {
	t.Parallel()

	lifecycle, id := newBenchmarkExtensionLifecycle()
	project := lifecycle.openProject()
	initial, ok := lifecycle.extensionState(id)
	if !ok {
		t.Fatal("expected initial state")
	}

	rt := &extensions.Runtime{
		Data: &domain.Extension{
			ID:      id,
			Name:    "Bench Rig",
			Enabled: true,
			State:   domain.ExtensionStateInstalled,
		},
	}
	project.resources.Extensions = []*extensions.Runtime{rt}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Concurrent readers inspecting scalar helpers and immutable Manifest/Index snapshots.
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = lifecycle.extensionToken(id)
				_, _ = lifecycle.extensionStatus(id)
				_, _, _ = resolveExtensionStatusForFn(lifecycle, nil, id)
				if st, ok := lifecycle.extensionState(id); ok {
					if st.Manifest != nil {
						_ = len(st.Manifest.Permissions)
						_ = st.Manifest.ID
					}
					if st.Index != nil {
						_ = st.Index.Routes["inspect"].ReadOnly
						_ = len(st.Index.Hooks)
					}
					_ = len(st.GrantedPermissions)
				}
			}
		})
	}

	// Concurrent writer cycling between published snapshots and revocation.
	for range 200 {
		next := initial
		lifecycle.setExtensionState(project, &next)
		matches := stopRevokedExtensions(project, initial.Digest)
		if len(matches) != 1 || matches[0].state.Status != domain.ExtensionStatusUntrusted {
			t.Fatalf("\nwanted:\n1 revoked match with untrusted status\ngot:\n%+v", matches)
		}
	}

	close(stop)
	wg.Wait()

	// The snapshot taken before any revocations must remain untouched.
	if initial.Status != domain.ExtensionStatusEnabled || initial.ExtensionToken == "" || len(initial.GrantedPermissions) == 0 {
		t.Fatalf("\nwanted:\ninitial snapshot unchanged\ngot:\n%+v", initial)
	}
}
