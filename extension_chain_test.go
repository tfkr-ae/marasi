package marasi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func preparePackagedHookExt(t *testing.T, pkgID string, hooks []domain.ExtensionHook, hooksLua string, perms []domain.ExtensionPermission) (*extensions.Runtime, uuid.UUID) {
	t.Helper()
	id := uuid.New()
	pkg := pkgID
	rt := &extensions.Runtime{
		Data: &domain.Extension{
			ID:        id,
			Name:      pkgID,
			PackageID: &pkg,
			Enabled:   true,
			HooksLua:  &hooksLua,
		},
	}
	rt.SetParentExecutionContext(context.Background())
	err := rt.PreparePackage(context.Background(), nil, nil, extensions.PackageSpec{
		PackageID:          pkgID,
		HooksLua:           &hooksLua,
		Index:              &domain.ExtensionIndex{Hooks: hooks, Routes: map[string]domain.ExtensionIndexRoute{}},
		Permissions:        perms,
		GrantedPermissions: perms,
	})
	if err != nil {
		t.Fatalf("PreparePackage %s: %v", pkgID, err)
	}
	return rt, id
}

func TestExtensionChain_SetupStripsHeaderAndEnforcesDepth(t *testing.T) {
	t.Parallel()

	t.Run("should populate Pair.ExtensionChain from self-client header and strip header from both self and external clients", func(t *testing.T) {
		proxy, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		extA, extB := uuid.New(), uuid.New()
		chainVal := core.FormatExtensionChain([]uuid.UUID{extA, extB})

		// External client: header is stripped and ignored.
		extReq := httptest.NewRequest(http.MethodGet, "http://example.com/ext", nil)
		extReq.Header.Set("x-extension-id", extB.String())
		extReq.Header.Set(core.ExtensionChainHeader, chainVal)
		extPair := &Pair{Request: extReq, ctx: extReq.Context()}
		if err := SetupRequestModifier(proxy, extPair); err != nil {
			t.Fatalf("SetupRequestModifier external: %v", err)
		}
		if extReq.Header.Get(core.ExtensionChainHeader) != "" || extReq.Header.Get("x-extension-id") != "" {
			t.Fatalf("expected internal extension headers stripped, got chain=%q id=%q",
				extReq.Header.Get(core.ExtensionChainHeader), extReq.Header.Get("x-extension-id"))
		}
		if extPair.ExtensionID != uuid.Nil || len(extPair.ExtensionChain) != 0 {
			t.Fatalf("\nwanted:\nempty extension attribution for external client\ngot:\nid=%v chain=%v",
				extPair.ExtensionID, extPair.ExtensionChain)
		}

		// Self client: header populates Pair.ExtensionChain and is stripped.
		selfReq := httptest.NewRequest(http.MethodGet, "http://example.com/self", nil)
		selfReq.Header.Set("x-extension-id", extB.String())
		selfReq.Header.Set(core.ExtensionChainHeader, chainVal)

		selfPair := &Pair{
			Request:      selfReq,
			ctx:          selfReq.Context(),
			requestState: requestState{admission: &projectAdmission{internal: true}},
		}
		if err := SetupRequestModifier(proxy, selfPair); err != nil {
			t.Fatalf("SetupRequestModifier self: %v", err)
		}
		if selfReq.Header.Get(core.ExtensionChainHeader) != "" || selfReq.Header.Get("x-extension-id") != "" {
			t.Fatalf("expected internal extension headers stripped on self client")
		}
		if selfPair.ExtensionID != extB || len(selfPair.ExtensionChain) != 2 || selfPair.ExtensionChain[0] != extA || selfPair.ExtensionChain[1] != extB {
			t.Fatalf("\nwanted:\nid=%v chain=[%v %v]\ngot:\nid=%v chain=%v", extB, extA, extB, selfPair.ExtensionID, selfPair.ExtensionChain)
		}
	})

	t.Run("should refuse extension-originated requests whose chain depth exceeds 4", func(t *testing.T) {
		proxy, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		chain := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()}
		req := httptest.NewRequest(http.MethodGet, "http://example.com/deep", nil)
		req.Header.Set("x-extension-id", chain[4].String())
		req.Header.Set(core.ExtensionChainHeader, core.FormatExtensionChain(chain))

		pair := &Pair{
			Request:      req,
			ctx:          req.Context(),
			requestState: requestState{admission: &projectAdmission{internal: true}},
		}
		if err := SetupRequestModifier(proxy, pair); err != nil {
			t.Fatalf("SetupRequestModifier: %v", err)
		}
		if !pair.FromMarasi() || pair.Response == nil || pair.Response.StatusCode != http.StatusBadGateway {
			t.Fatalf("\nwanted:\n502 proxy error response for chain depth > 4\ngot:\nfromMarasi=%v res=%v", pair.FromMarasi(), pair.Response)
		}
		if !strings.Contains(pair.proxyError, "chain depth") {
			t.Fatalf("\nwanted:\nchain depth error message\ngot:\n%q", pair.proxyError)
		}

		// LaunchWithOptions also refuses chain depth > 4 before registering or dialing.
		_, launchErr := proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:            []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"),
			LaunchpadID:    uuid.New(),
			Mode:           domain.LaunchModeNormal,
			ExtensionID:    chain[4],
			ExtensionChain: chain,
		})
		if launchErr == nil || !strings.Contains(launchErr.Error(), "chain depth") {
			t.Fatalf("\nwanted:\nchain depth error from LaunchWithOptions\ngot:\n%v", launchErr)
		}
	})
}

func TestExtensionChain_HooksSkipEveryExtensionInChain(t *testing.T) {
	t.Parallel()

	t.Run("should skip extensions in Pair.ExtensionChain across HTTP request, HTTP response, WebSocket message, and Stream message hooks", func(t *testing.T) {
		proxy, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		mkHooks := func(tag string) string {
			return `
return {
	request = function(req)
		req:headers():add("X-Req-Hit", "` + tag + `")
	end,
	response = function(res)
		res:headers():add("X-Res-Hit", "` + tag + `")
	end,
	ws_message = function(msg)
		msg:set_payload(msg:payload() .. "|` + tag + `")
	end,
	stream_message = function(msg)
		msg:set_payload(msg:payload() .. "|` + tag + `")
	end,
}
`
		}
		allHooks := []domain.ExtensionHook{"request", "response", "stream_message", "ws_message"}
		perms := []domain.ExtensionPermission{domain.PermissionHooksWrite}

		extA, idA := preparePackagedHookExt(t, "tfkr/ext-a", allHooks, mkHooks("A"), perms)
		extB, idB := preparePackagedHookExt(t, "tfkr/ext-b", allHooks, mkHooks("B"), perms)
		extC, _ := preparePackagedHookExt(t, "tfkr/ext-c", allHooks, mkHooks("C"), perms)
		proxy.AddExtension(extA)
		proxy.AddExtension(extB)
		proxy.AddExtension(extC)

		// Pair originated by A -> B: both A and B are in ExtensionChain, only C must run.
		req := httptest.NewRequest(http.MethodGet, "http://example.com/chain", nil)
		pair := NewTestPair(req)
		pair.ExtensionID = idB
		pair.ExtensionChain = []uuid.UUID{idA, idB}

		// 1. HTTP request hook
		if err := ExtensionsRequestModifier(proxy, pair); err != nil {
			t.Fatalf("ExtensionsRequestModifier: %v", err)
		}
		if got := strings.Join(pair.Request.Header.Values("X-Req-Hit"), ","); got != "C" {
			t.Fatalf("HTTP request hooks\nwanted:\nC\ngot:\n%q", got)
		}

		// 2. HTTP response hook
		pair.Response = &http.Response{
			StatusCode: 200,
			Status:     "200 OK",
			Header:     http.Header{},
			Body:       http.NoBody,
			Request:    pair.Request,
		}
		if err := ExtensionsResponseModifier(proxy, pair); err != nil {
			t.Fatalf("ExtensionsResponseModifier: %v", err)
		}
		if got := strings.Join(pair.Response.Header.Values("X-Res-Hit"), ","); got != "C" {
			t.Fatalf("HTTP response hooks\nwanted:\nC\ngot:\n%q", got)
		}

		// 3. WebSocket message hook
		wsMsg := &marasiws.Message{ID: uuid.New(), Opcode: 1, Payload: []byte("ws")}
		processWebSocketMessageExtensionsChain(context.Background(), proxy, pair.effectiveExtensionChain(), wsMsg)
		if got := string(wsMsg.Payload); got != "ws|C" {
			t.Fatalf("WS message hooks\nwanted:\nws|C\ngot:\n%q", got)
		}

		// 4. Stream message hook
		streamMsg := &stream.LiveMessage{ID: uuid.New(), Framing: stream.FramingSSE, Payload: []byte("st"), Metadata: map[string]any{}}
		processStreamMessageExtensionsChain(context.Background(), proxy, pair.effectiveExtensionChain(), streamMsg)
		if got := string(streamMsg.Payload); got != "st|C" {
			t.Fatalf("Stream message hooks\nwanted:\nst|C\ngot:\n%q", got)
		}
	})
}
