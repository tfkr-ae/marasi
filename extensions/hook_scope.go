package extensions

import (
	"fmt"
	"net/http"
	"net/url"
	"sync/atomic"

	"github.com/Shopify/go-lua"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// hookInvocationScope bounds the lifetime of all userdata handles passed into
// or derived during a single packaged hook invocation. Each invocation obtains
// a unique monotonic epoch from vmInstance; resetting active to 0 when the hook
// returns immediately invalidates every handle sharing that epoch without
// allocating a per-call revocation object.
type hookInvocationScope struct {
	active *atomic.Uint64
	epoch  uint64
}

func (s hookInvocationScope) isLive() bool {
	return s.active != nil && s.epoch != 0
}

func (s hookInvocationScope) isRevoked() bool {
	return s.active != nil && s.active.Load() != s.epoch
}

type hookScoped interface {
	hookScope() hookInvocationScope
}

type handleOwnership uint8

const (
	handleOwnerDetached handleOwnership = iota
	handleOwnerLiveHook
	handleOwnerBuilder
)

type ownedHandle interface {
	handleOwner() handleOwnership
}

type scopedHandle[T any] struct {
	value T
	scope hookInvocationScope
}

func (h *scopedHandle[T]) hookScope() hookInvocationScope {
	if h == nil {
		return hookInvocationScope{}
	}
	return h.scope
}

func (h *scopedHandle[T]) handleOwner() handleOwnership {
	if h != nil && h.scope.isLive() {
		return handleOwnerLiveHook
	}
	return handleOwnerDetached
}

type builderHeaderHandle struct {
	builder *RequestBuilder
}

func (h *builderHeaderHandle) handleOwner() handleOwnership {
	return handleOwnerBuilder
}

type builderURLHandle struct {
	url *url.URL
}

func (h *builderURLHandle) handleOwner() handleOwnership {
	return handleOwnerBuilder
}

func userDataOwnership(l *lua.State, idx int) handleOwnership {
	if l.Top() < idx || l.TypeOf(idx) != lua.TypeUserData {
		return handleOwnerDetached
	}
	if owned, ok := l.ToUserData(idx).(ownedHandle); ok {
		return owned.handleOwner()
	}
	return handleOwnerDetached
}

func checkNotRevokedUserData(l *lua.State, idx int, owner string) {
	if l.Top() < idx || l.TypeOf(idx) != lua.TypeUserData {
		return
	}
	if scoped, ok := l.ToUserData(idx).(hookScoped); ok && scoped.hookScope().isRevoked() {
		lua.Errorf(l, "%s", fmt.Sprintf("hook handle %s has expired and cannot be used after the hook returns", owner))
	}
}

func pushScopedHandle[T any](l *lua.State, metatable string, value T, scope hookInvocationScope) {
	pushScopedHandleWithMetaSlot(l, metatable, 0, value, scope)
}

func pushScopedHandleWithMetaSlot[T any](l *lua.State, metatable string, metaSlot int, value T, scope hookInvocationScope) {
	if scope.isLive() {
		l.PushUserData(&scopedHandle[T]{value: value, scope: scope})
	} else {
		l.PushUserData(value)
	}
	if metaSlot > 0 {
		l.RawGetInt(lua.RegistryIndex, metaSlot)
		l.SetMetaTable(-2)
	} else {
		lua.SetMetaTableNamed(l, metatable)
	}
}

func checkScopedHandle[T any](l *lua.State, idx int, metatable, expected string) (T, hookInvocationScope) {
	ud := lua.CheckUserData(l, idx, metatable)
	switch v := ud.(type) {
	case T:
		return v, hookInvocationScope{}
	case *scopedHandle[T]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle %s has expired and cannot be used after the hook returns", metatable)
		}
		return v.value, v.scope
	default:
		lua.ArgumentError(l, idx, expected)
		var zero T
		return zero, hookInvocationScope{}
	}
}

func tryScopedHandle[T any](l *lua.State, idx int, metatable string) (T, bool) {
	switch v := l.ToUserData(idx).(type) {
	case T:
		return v, true
	case *scopedHandle[T]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle %s has expired and cannot be used after the hook returns", metatable)
		}
		return v.value, true
	default:
		var zero T
		return zero, false
	}
}

func pushRequestHandle(l *lua.State, req *Request, scope hookInvocationScope) {
	pushScopedHandle(l, "req", req, scope)
}

func pushHeaderHandle(l *lua.State, header *http.Header, scope hookInvocationScope) {
	pushScopedHandle(l, "header", header, scope)
}

func pushBuilderHeaderHandle(l *lua.State, builder *RequestBuilder) {
	l.PushUserData(&builderHeaderHandle{builder: builder})
	lua.SetMetaTableNamed(l, "header")
}

func pushURLHandle(l *lua.State, u *url.URL, scope hookInvocationScope) {
	pushScopedHandle(l, "url", u, scope)
}

func pushBuilderURLHandle(l *lua.State, u *url.URL) {
	l.PushUserData(&builderURLHandle{url: u})
	lua.SetMetaTableNamed(l, "url")
}

func pushHookValueWithMetaSlot(l *lua.State, metatable string, metaSlot int, value any, scope hookInvocationScope) {
	switch v := value.(type) {
	case *Request:
		pushScopedHandleWithMetaSlot(l, "req", metaSlot, v, scope)
	case *http.Response:
		pushScopedHandleWithMetaSlot(l, "res", metaSlot, v, scope)
	case *marasiws.Message:
		pushScopedHandleWithMetaSlot(l, "wsmsg", metaSlot, v, scope)
	case *stream.LiveMessage:
		pushScopedHandleWithMetaSlot(l, streamMessageType, metaSlot, v, scope)
	default:
		l.PushUserData(value)
		if metaSlot > 0 {
			l.RawGetInt(lua.RegistryIndex, metaSlot)
			l.SetMetaTable(-2)
		} else {
			lua.SetMetaTableNamed(l, metatable)
		}
	}
}

func checkRequestHandle(l *lua.State, idx int) (*Request, hookInvocationScope) {
	return checkScopedHandle[*Request](l, idx, "req", "expected request object")
}

func tryRequestHandle(l *lua.State, idx int) (*Request, bool) {
	return tryScopedHandle[*Request](l, idx, "req")
}

func checkResponseHandle(l *lua.State, idx int) (*http.Response, hookInvocationScope) {
	return checkScopedHandle[*http.Response](l, idx, "res", "expected response object")
}

func tryResponseHandle(l *lua.State, idx int) (*http.Response, bool) {
	return tryScopedHandle[*http.Response](l, idx, "res")
}

func checkWebSocketMessageHandle(l *lua.State, idx int) (*marasiws.Message, hookInvocationScope) {
	return checkScopedHandle[*marasiws.Message](l, idx, "wsmsg", "expected wsmsg object")
}

func checkStreamMessageHandle(l *lua.State, idx int) (*stream.LiveMessage, hookInvocationScope) {
	return checkScopedHandle[*stream.LiveMessage](l, idx, streamMessageType, "expected streammsg object")
}

func checkHeaderTarget(l *lua.State, idx int) (*http.Header, hookInvocationScope, *RequestBuilder) {
	ud := lua.CheckUserData(l, idx, "header")
	switch v := ud.(type) {
	case *http.Header:
		return v, hookInvocationScope{}, nil
	case *scopedHandle[*http.Header]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle header has expired and cannot be used after the hook returns")
		}
		return v.value, v.scope, nil
	case *builderHeaderHandle:
		return &v.builder.headers, hookInvocationScope{}, v.builder
	default:
		lua.ArgumentError(l, idx, "expected header object")
		return nil, hookInvocationScope{}, nil
	}
}

func checkHeaderHandle(l *lua.State, idx int) (*http.Header, hookInvocationScope) {
	header, scope, _ := checkHeaderTarget(l, idx)
	return header, scope
}

func checkURLHandle(l *lua.State, idx int) (*url.URL, hookInvocationScope) {
	ud := lua.CheckUserData(l, idx, "url")
	switch v := ud.(type) {
	case *url.URL:
		return v, hookInvocationScope{}
	case *scopedHandle[*url.URL]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle url has expired and cannot be used after the hook returns")
		}
		return v.value, v.scope
	case *builderURLHandle:
		return v.url, hookInvocationScope{}
	default:
		lua.ArgumentError(l, idx, "expected url object")
		return nil, hookInvocationScope{}
	}
}
