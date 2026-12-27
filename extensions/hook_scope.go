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
// or derived during a single packaged hook invocation. Calling revoke() in Go
// when the hook returns immediately invalidates every handle sharing it.
type hookInvocationScope struct {
	revoked atomic.Bool
}

func (s *hookInvocationScope) revoke() {
	if s != nil {
		s.revoked.Store(true)
	}
}

func (s *hookInvocationScope) isRevoked() bool {
	return s != nil && s.revoked.Load()
}

type hookScoped interface {
	hookScope() *hookInvocationScope
}

type scopedHandle[T any] struct {
	value T
	scope *hookInvocationScope
}

func (h *scopedHandle[T]) hookScope() *hookInvocationScope {
	if h == nil {
		return nil
	}
	return h.scope
}

func isHookScopedUserData(l *lua.State, idx int) bool {
	if l.Top() < idx || l.TypeOf(idx) != lua.TypeUserData {
		return false
	}
	scoped, ok := l.ToUserData(idx).(hookScoped)
	return ok && scoped.hookScope() != nil
}

func checkNotRevokedUserData(l *lua.State, idx int, owner string) {
	if l.Top() < idx || l.TypeOf(idx) != lua.TypeUserData {
		return
	}
	if scoped, ok := l.ToUserData(idx).(hookScoped); ok && scoped.hookScope().isRevoked() {
		lua.Errorf(l, "%s", fmt.Sprintf("hook handle %s has expired and cannot be used after the hook returns", owner))
	}
}

func pushScopedHandle[T any](l *lua.State, metatable string, value T, scope *hookInvocationScope) {
	if scope != nil {
		l.PushUserData(&scopedHandle[T]{value: value, scope: scope})
	} else {
		l.PushUserData(value)
	}
	lua.SetMetaTableNamed(l, metatable)
}

func checkScopedHandle[T any](l *lua.State, idx int, metatable, expected string) (T, *hookInvocationScope) {
	ud := lua.CheckUserData(l, idx, metatable)
	switch v := ud.(type) {
	case T:
		return v, nil
	case *scopedHandle[T]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle %s has expired and cannot be used after the hook returns", metatable)
		}
		return v.value, v.scope
	default:
		lua.ArgumentError(l, idx, expected)
		var zero T
		return zero, nil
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

func pushRequestHandle(l *lua.State, req *Request, scope *hookInvocationScope) {
	pushScopedHandle(l, "req", req, scope)
}

func pushResponseHandle(l *lua.State, res *http.Response, scope *hookInvocationScope) {
	pushScopedHandle(l, "res", res, scope)
}

func pushWebSocketMessageHandle(l *lua.State, msg *marasiws.Message, scope *hookInvocationScope) {
	pushScopedHandle(l, "wsmsg", msg, scope)
}

func pushStreamMessageHandle(l *lua.State, msg *stream.LiveMessage, scope *hookInvocationScope) {
	pushScopedHandle(l, streamMessageType, msg, scope)
}

func pushHeaderHandle(l *lua.State, header *http.Header, scope *hookInvocationScope) {
	pushScopedHandle(l, "header", header, scope)
}

func pushURLHandle(l *lua.State, u *url.URL, scope *hookInvocationScope) {
	pushScopedHandle(l, "url", u, scope)
}

func pushHookValue(l *lua.State, metatable string, value any, scope *hookInvocationScope) {
	switch v := value.(type) {
	case *Request:
		pushRequestHandle(l, v, scope)
	case *http.Response:
		pushResponseHandle(l, v, scope)
	case *marasiws.Message:
		pushWebSocketMessageHandle(l, v, scope)
	case *stream.LiveMessage:
		pushStreamMessageHandle(l, v, scope)
	default:
		l.PushUserData(value)
		lua.SetMetaTableNamed(l, metatable)
	}
}

func checkRequestHandle(l *lua.State, idx int) (*Request, *hookInvocationScope) {
	return checkScopedHandle[*Request](l, idx, "req", "expected request object")
}

func tryRequestHandle(l *lua.State, idx int) (*Request, bool) {
	return tryScopedHandle[*Request](l, idx, "req")
}

func checkResponseHandle(l *lua.State, idx int) (*http.Response, *hookInvocationScope) {
	return checkScopedHandle[*http.Response](l, idx, "res", "expected response object")
}

func tryResponseHandle(l *lua.State, idx int) (*http.Response, bool) {
	return tryScopedHandle[*http.Response](l, idx, "res")
}

func checkWebSocketMessageHandle(l *lua.State, idx int) (*marasiws.Message, *hookInvocationScope) {
	return checkScopedHandle[*marasiws.Message](l, idx, "wsmsg", "expected wsmsg object")
}

func checkStreamMessageHandle(l *lua.State, idx int) (*stream.LiveMessage, *hookInvocationScope) {
	return checkScopedHandle[*stream.LiveMessage](l, idx, streamMessageType, "expected streammsg object")
}

func checkHeaderHandle(l *lua.State, idx int) (*http.Header, *hookInvocationScope) {
	return checkScopedHandle[*http.Header](l, idx, "header", "expected header object")
}

func checkURLHandle(l *lua.State, idx int) (*url.URL, *hookInvocationScope) {
	return checkScopedHandle[*url.URL](l, idx, "url", "expected url object")
}
